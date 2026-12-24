package services

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/romaxa55/iptv-parser/internal/models"
	"github.com/romaxa55/iptv-parser/internal/repositories"
	"github.com/sirupsen/logrus"
)

type SyncService struct {
	repo   *repositories.IPTVRepository
	logger *logrus.Logger
}

func NewSyncService(repo *repositories.IPTVRepository, logger *logrus.Logger) *SyncService {
	return &SyncService{repo: repo, logger: logger}
}

type m3uEntry struct {
	Name      string
	Group     string
	TvgRec    int
	StreamURL string
}

func (s *SyncService) SyncPlaylist(playlistURL string) error {
	s.logger.Infof("Fetching playlist: %s", playlistURL)

	resp, err := http.Get(playlistURL)
	if err != nil {
		return fmt.Errorf("fetch playlist: %w", err)
	}
	defer resp.Body.Close()

	entries, err := parseM3U(resp.Body)
	if err != nil {
		return fmt.Errorf("parse m3u: %w", err)
	}

	// Deduplicate channels by name to prevent identical channels from showing up twice
	seenNames := make(map[string]bool)
	var uniqueEntries []m3uEntry
	for _, e := range entries {
		nameKey := strings.ToLower(strings.TrimSpace(e.Name))
		if nameKey == "" || seenNames[nameKey] {
			continue
		}
		seenNames[nameKey] = true
		uniqueEntries = append(uniqueEntries, e)
	}
	entries = uniqueEntries

	s.logger.Infof("Parsed %d unique channels from playlist", len(entries))

	channels := make([]*models.Channel, 0, len(entries))
	for _, e := range entries {
		channels = append(channels, &models.Channel{
			Name:      e.Name,
			GroupTitle: e.Group,
			StreamURL: e.StreamURL,
			TvgRec:    e.TvgRec,
		})
	}

	n, err := s.repo.UpsertChannelsBatch(channels)
	if err != nil {
		return fmt.Errorf("upsert channels: %w", err)
	}

	streamURLs := make([]string, 0, len(channels))
	for _, ch := range channels {
		if ch.StreamURL != "" {
			streamURLs = append(streamURLs, ch.StreamURL)
		}
	}
	if deleted, err := s.repo.DeleteChannelsNotIn(streamURLs); err != nil {
		s.logger.Warnf("Failed to clean stale channels: %v", err)
	} else if deleted > 0 {
		s.logger.Infof("Removed %d stale channels not in current playlist", deleted)
	}

	s.logger.Infof("Synced %d channels to database", n)
	_ = s.repo.UpdateSyncTime("last_playlist_sync")
	return nil
}

func parseM3U(r io.Reader) ([]m3uEntry, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)

	var entries []m3uEntry
	var current m3uEntry
	hasInfo := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		if strings.HasPrefix(line, "#EXTINF:") {
			hasInfo = true
			current = m3uEntry{}

			// Parse tvg-rec
			if idx := strings.Index(line, `tvg-rec="`); idx != -1 {
				rest := line[idx+9:]
				if end := strings.Index(rest, `"`); end != -1 {
					current.TvgRec, _ = strconv.Atoi(rest[:end])
				}
			}

			// Parse channel name (after last comma)
			if idx := strings.LastIndex(line, ","); idx != -1 {
				current.Name = strings.TrimSpace(line[idx+1:])
			}
		} else if strings.HasPrefix(line, "#EXTGRP:") {
			current.Group = strings.TrimSpace(line[8:])
		} else if hasInfo && !strings.HasPrefix(line, "#") && line != "" {
			current.StreamURL = line
			entries = append(entries, current)
			hasInfo = false
		}
	}

	return entries, scanner.Err()
}

// --- EPG Sync (streaming XML into one transaction) ---

// epgSyncTimeout ends a hung download: it must not hold the sync lock forever.
const epgSyncTimeout = 15 * time.Minute

type epgStats struct {
	channels, programmes, ended int
}

type xmlChannel struct {
	ID           string   `xml:"id,attr"`
	DisplayNames []string `xml:"display-name"`
	Icon         struct {
		Src string `xml:"src,attr"`
	} `xml:"icon"`
}

type xmlProgramme struct {
	Start    string `xml:"start,attr"`
	Stop     string `xml:"stop,attr"`
	Channel  string `xml:"channel,attr"`
	Title    string `xml:"title"`
	Desc     string `xml:"desc"`
	Category string `xml:"category"`
	Icon     struct {
		Src string `xml:"src,attr"`
	} `xml:"icon"`
}

// SyncEPG reloads the whole guide. It returns repositories.ErrEpgSyncInProgress when another replica is
// already loading: two loads at once stored every programme twice.
func (s *SyncService) SyncEPG(epgURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), epgSyncTimeout)
	defer cancel()

	var stats epgStats
	inserted, err := s.repo.ReplaceEpgPrograms(func(add func(*models.EpgProgram) error) error {
		var err error
		stats, err = s.streamEPG(ctx, epgURL, add)
		return err
	})
	if err != nil {
		return err
	}

	s.logger.Infof("EPG sync done: %d channels, %d programmes parsed, %d already ended, %d inserted",
		stats.channels, stats.programmes, stats.ended, inserted)
	return nil
}

// streamEPG reads the XMLTV feed and passes current and upcoming programmes of our channels to add.
func (s *SyncService) streamEPG(ctx context.Context, epgURL string, add func(*models.EpgProgram) error) (stats epgStats, err error) {
	s.logger.Infof("Fetching EPG: %s", epgURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, epgURL, nil)
	if err != nil {
		return stats, fmt.Errorf("fetch epg: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return stats, fmt.Errorf("fetch epg: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return stats, fmt.Errorf("fetch epg: status %s", resp.Status)
	}

	var reader io.Reader = resp.Body
	if strings.HasSuffix(epgURL, ".gz") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return stats, fmt.Errorf("gzip reader: %w", err)
		}
		defer gz.Close()
		reader = gz
	}

	decoder := xml.NewDecoder(reader)
	decoder.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		return input, nil
	}

	// Stream XML: collect <channel> elements first (small), then process <programme> on the fly
	epgChannelNames := make(map[string][]string, 4000)
	epgChannelLogos := make(map[string]string, 4000)

	channelsByName, err := s.repo.GetAllChannelsByName()
	if err != nil {
		return stats, fmt.Errorf("get channels by name: %w", err)
	}

	// Build normalized name index for fuzzy matching (multiple DB channels may share a normalized name)
	normalizedDB := make(map[string][]int, len(channelsByName))
	for name, id := range channelsByName {
		key := normalizeChannelName(name)
		normalizedDB[key] = append(normalizedDB[key], id)
	}

	// Streaming parse: decode element-by-element
	var epgToDBChannels map[string][]int
	now := time.Now()

	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("xml token: %w", err)
		}

		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch se.Name.Local {
		case "channel":
			var ch xmlChannel
			if err := decoder.DecodeElement(&ch, &se); err != nil {
				s.logger.Warnf("skip bad channel element: %v", err)
				continue
			}
			epgChannelNames[ch.ID] = ch.DisplayNames
			if ch.Icon.Src != "" {
				epgChannelLogos[ch.ID] = ch.Icon.Src
			}
			stats.channels++

		case "programme":
			if epgToDBChannels == nil {
				epgToDBChannels = make(map[string][]int, len(epgChannelNames))
				exactMatch := 0
				fuzzyMatch := 0
				for epgID, displayNames := range epgChannelNames {
					for _, dn := range displayNames {
						if dbID, ok := channelsByName[dn]; ok {
							epgToDBChannels[epgID] = appendUnique(epgToDBChannels[epgID], dbID)
							exactMatch++
						}
					}
					// Also try fuzzy: picks up HD/FHD/SD variants that differ only by suffix
					for _, dn := range displayNames {
						norm := normalizeChannelName(dn)
						if dbIDs, ok := normalizedDB[norm]; ok {
							for _, id := range dbIDs {
								epgToDBChannels[epgID] = appendUnique(epgToDBChannels[epgID], id)
							}
							fuzzyMatch++
						}
					}
				}
				totalMapped := 0
				for _, ids := range epgToDBChannels {
					totalMapped += len(ids)
				}
				s.logger.Infof("Parsed %d EPG channels, matched %d EPG->%d DB channels (exact=%d, fuzzy=%d), unmatched=%d",
					stats.channels, len(epgToDBChannels), totalMapped, exactMatch, fuzzyMatch,
					stats.channels-len(epgToDBChannels))

				unmatchedSample := 0
				for epgID, displayNames := range epgChannelNames {
					if _, ok := epgToDBChannels[epgID]; !ok {
						if unmatchedSample < 30 {
							s.logger.Debugf("Unmatched EPG channel id=%s names=%v", epgID, displayNames)
							unmatchedSample++
						}
					}
				}

				dbLogos := make(map[int]string)
				for epgID, logoURL := range epgChannelLogos {
					if dbIDs, ok := epgToDBChannels[epgID]; ok {
						for _, dbID := range dbIDs {
							dbLogos[dbID] = logoURL
						}
					}
				}
				if len(dbLogos) > 0 {
					if err := s.repo.UpdateChannelLogos(dbLogos); err != nil {
						s.logger.Warnf("failed to update channel logos: %v", err)
					} else {
						s.logger.Infof("Updated %d channel logos from EPG", len(dbLogos))
					}
				}
			}

			var prog xmlProgramme
			if err := decoder.DecodeElement(&prog, &se); err != nil {
				s.logger.Warnf("skip bad programme element: %v", err)
				continue
			}
			stats.programmes++

			dbChannelIDs, ok := epgToDBChannels[prog.Channel]
			if !ok {
				continue
			}

			startTime, err := parseXMLTVTime(prog.Start)
			if err != nil {
				continue
			}
			endTime, err := parseXMLTVTime(prog.Stop)
			if err != nil {
				continue
			}
			// The API shows only current and upcoming programmes, the feed carries a week of the past
			if !endTime.After(now) {
				stats.ended++
				continue
			}

			for _, dbChannelID := range dbChannelIDs {
				p := &models.EpgProgram{
					ChannelID: dbChannelID,
					Title:     prog.Title,
					StartTime: startTime,
					EndTime:   endTime,
				}
				if prog.Desc != "" {
					p.Description = &prog.Desc
				}
				if prog.Category != "" {
					p.Category = &prog.Category
				}
				if prog.Icon.Src != "" {
					p.Icon = &prog.Icon.Src
				}

				if err := add(p); err != nil {
					return stats, fmt.Errorf("store programme: %w", err)
				}
			}
		}
	}

	return stats, nil
}

func appendUnique(slice []int, val int) []int {
	for _, v := range slice {
		if v == val {
			return slice
		}
	}
	return append(slice, val)
}

func normalizeChannelName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, suffix := range []string{" hd", " fhd", " sd", " 4k", " uhd", " hevc", " h265", " orig"} {
		n = strings.TrimSuffix(n, suffix)
	}
	n = strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '_' || r == '.' || r == '+' {
			return -1
		}
		return r
	}, n)
	return n
}

func parseXMLTVTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	// Format: 20060102150405 +0300
	if len(s) >= 14 {
		layout := "20060102150405 -0700"
		if !strings.Contains(s, " ") {
			layout = "20060102150405"
		}
		return time.Parse(layout, s)
	}
	return time.Time{}, fmt.Errorf("invalid time: %s", s)
}
