package repositories

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
	"github.com/romaxa55/iptv-parser/internal/models"
)

type NowPlayingItem struct {
	ChannelID    int                `json:"channelId"`
	ChannelName  string             `json:"channelName"`
	GroupTitle   string             `json:"groupTitle"`
	LogoURL      *string            `json:"logoUrl,omitempty"`
	ThumbnailURL *string            `json:"thumbnailUrl,omitempty"`
	Program      *models.EpgProgram `json:"program"`
}

func (r *IPTVRepository) GetCurrentProgram(channelID int) (*models.EpgProgram, error) {
	now := time.Now()
	p := &models.EpgProgram{}
	err := r.db.QueryRow(`
		SELECT id, channel_id, title, description, category, icon, start_time, end_time, lang
		FROM epg_programs
		WHERE channel_id = $1 AND start_time <= $2 AND end_time > $2
		ORDER BY start_time DESC
		LIMIT 1`, channelID, now).Scan(
		&p.ID, &p.ChannelID, &p.Title, &p.Description, &p.Category,
		&p.Icon, &p.StartTime, &p.EndTime, &p.Lang)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

func (r *IPTVRepository) GetProgramsForChannel(channelID int, limit int) ([]*models.EpgProgram, error) {
	now := time.Now()
	rows, err := r.db.Query(`
		SELECT id, channel_id, title, description, category, icon, start_time, end_time, lang
		FROM epg_programs
		WHERE channel_id = $1 AND end_time > $2
		ORDER BY start_time ASC
		LIMIT $3`, channelID, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var programs []*models.EpgProgram
	for rows.Next() {
		p := &models.EpgProgram{}
		if err := rows.Scan(&p.ID, &p.ChannelID, &p.Title, &p.Description,
			&p.Category, &p.Icon, &p.StartTime, &p.EndTime, &p.Lang); err != nil {
			return nil, err
		}
		programs = append(programs, p)
	}
	return programs, nil
}

func (r *IPTVRepository) GetNowPlaying(category *string, limit, offset int) ([]*NowPlayingItem, int, error) {
	now := time.Now()

	queryStr := `
		WITH unique_channels AS (
			SELECT DISTINCT ON (c.id) c.id, c.name, c.group_title, c.logo_url, c.thumbnail_url,
				   ep.id as ep_id, ep.channel_id, ep.title, ep.description, ep.category, ep.icon,
				   ep.start_time, ep.end_time, ep.lang
			FROM channels c
			LEFT JOIN epg_programs ep ON c.id = ep.channel_id AND ep.start_time <= $1 AND ep.end_time > $1
			WHERE 1=1
	`
	countQueryStr := `
		SELECT COUNT(DISTINCT c.id)
		FROM channels c
		WHERE 1=1
	`

	args := []interface{}{now}
	argIdx := 2

	if category != nil {
		queryStr += fmt.Sprintf(" AND c.group_title = $%d", argIdx)
		countQueryStr += fmt.Sprintf(" AND c.group_title = $%d", argIdx-1) // countQueryStr doesn't use $1 (now), so category is $1
		args = append(args, *category)
		argIdx++
	}

	var total int
	// Note: count query uses only category arg
	countArgs := args[1:]
	if err := r.db.QueryRow(countQueryStr, countArgs...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// We order by c.id, then start_time DESC for DISTINCT ON
	queryStr += fmt.Sprintf(`
			ORDER BY c.id, ep.start_time DESC
		)
		SELECT * FROM unique_channels
		ORDER BY (ep_id IS NOT NULL) DESC, name ASC, id ASC
		LIMIT $%d OFFSET $%d`, argIdx, argIdx+1)
	args = append(args, limit, offset)

	rows, err := r.db.Query(queryStr, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var items []*NowPlayingItem
	for rows.Next() {
		item := &NowPlayingItem{}
		var epID sql.NullInt64
		var epChannelID sql.NullInt64
		var epTitle sql.NullString
		var epDesc sql.NullString
		var epCategory sql.NullString
		var epIcon sql.NullString
		var epStart sql.NullTime
		var epEnd sql.NullTime
		var epLang sql.NullString

		if err := rows.Scan(
			&item.ChannelID, &item.ChannelName, &item.GroupTitle, &item.LogoURL, &item.ThumbnailURL,
			&epID, &epChannelID, &epTitle, &epDesc, &epCategory, &epIcon,
			&epStart, &epEnd, &epLang,
		); err != nil {
			return nil, 0, err
		}

		if epID.Valid {
			var desc, cat, icon, lang *string
			if epDesc.Valid { desc = &epDesc.String }
			if epCategory.Valid { cat = &epCategory.String }
			if epIcon.Valid { icon = &epIcon.String }
			if epLang.Valid { lang = &epLang.String }

			item.Program = &models.EpgProgram{
				ID:          int(epID.Int64),
				ChannelID:   int(epChannelID.Int64),
				Title:       epTitle.String,
				Description: desc,
				Category:    cat,
				Icon:        icon,
				StartTime:   epStart.Time,
				EndTime:     epEnd.Time,
				Lang:        lang,
			}
		} else {
			item.Program = nil
		}
		items = append(items, item)
	}
	return items, total, nil
}

func (r *IPTVRepository) GetUpcomingAll(withinMinutes int, limit int) ([]*NowPlayingItem, error) {
	now := time.Now()
	until := now.Add(time.Duration(withinMinutes) * time.Minute)
	rows, err := r.db.Query(`
		WITH unique_channels AS (
			SELECT DISTINCT ON (c.id) c.id, c.name, c.group_title, c.logo_url, c.thumbnail_url,
				   ep.id as ep_id, ep.channel_id, ep.title, ep.description, ep.category, ep.icon,
				   ep.start_time, ep.end_time, ep.lang
			FROM epg_programs ep
			JOIN channels c ON c.id = ep.channel_id
			WHERE ep.start_time > $1 AND ep.start_time <= $2
			  AND c.group_title NOT IN ('Взрослые')
			ORDER BY c.id, ep.start_time ASC
		)
		SELECT * FROM unique_channels
		ORDER BY start_time ASC
		LIMIT $3`, now, until, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []*NowPlayingItem
	for rows.Next() {
		item := &NowPlayingItem{}
		p := &models.EpgProgram{}
		if err := rows.Scan(
			&item.ChannelID, &item.ChannelName, &item.GroupTitle, &item.LogoURL, &item.ThumbnailURL,
			&p.ID, &p.ChannelID, &p.Title, &p.Description, &p.Category, &p.Icon,
			&p.StartTime, &p.EndTime, &p.Lang,
		); err != nil {
			return nil, err
		}
		item.Program = p
		items = append(items, item)
	}
	return items, nil
}

func (r *IPTVRepository) GetFeaturedNowPlaying(limit int) ([]*NowPlayingItem, error) {
	now := time.Now()
	rows, err := r.db.Query(`
		WITH unique_channels AS (
			SELECT DISTINCT ON (c.id) c.id, c.name, c.group_title, c.logo_url, c.thumbnail_url,
				   ep.id as ep_id, ep.channel_id, ep.title, ep.description, ep.category, ep.icon,
				   ep.start_time, ep.end_time, ep.lang
			FROM epg_programs ep
			JOIN channels c ON c.id = ep.channel_id
			WHERE ep.start_time <= $1 AND ep.end_time > $1
			  AND c.group_title NOT IN ('Взрослые')
			  AND EXTRACT(EPOCH FROM ($1 - ep.start_time)) / NULLIF(EXTRACT(EPOCH FROM (ep.end_time - ep.start_time)), 0) < 0.30
			ORDER BY c.id, ep.start_time DESC
		)
		SELECT * FROM unique_channels
		ORDER BY
		  CASE WHEN icon IS NOT NULL AND icon != '' THEN 0 ELSE 1 END,
		  start_time DESC
		LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []*NowPlayingItem
	for rows.Next() {
		item := &NowPlayingItem{}
		p := &models.EpgProgram{}
		if err := rows.Scan(
			&item.ChannelID, &item.ChannelName, &item.GroupTitle, &item.LogoURL, &item.ThumbnailURL,
			&p.ID, &p.ChannelID, &p.Title, &p.Description, &p.Category, &p.Icon,
			&p.StartTime, &p.EndTime, &p.Lang,
		); err != nil {
			return nil, err
		}
		item.Program = p
		items = append(items, item)
	}
	return items, nil
}

// epgSyncLockKey is the advisory lock that keeps the guide load single across API replicas.
const epgSyncLockKey int64 = 7_300_142_042

// ErrEpgSyncInProgress means another replica or request is loading the guide right now.
var ErrEpgSyncInProgress = errors.New("another EPG sync is in progress")

// ReplaceEpgPrograms swaps the whole guide in one transaction. fill streams the new rows into a temporary
// table, which writes no WAL; only then the old rows go. On any error readers keep the previous guide.
// There is no context on purpose: lib/pq reads the connection in the background during COPY, and the rollback
// database/sql starts on a cancelled context races with it. fill must limit its own time.
func (r *IPTVRepository) ReplaceEpgPrograms(fill func(add func(*models.EpgProgram) error) error) (int64, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// The keepalives drop the lock within a minute when the node of this pod disappears during the COPY
	if _, err := tx.Exec(`
		SET LOCAL statement_timeout = '20min';
		SET LOCAL tcp_keepalives_idle = 30;
		SET LOCAL tcp_keepalives_interval = 10;
		SET LOCAL tcp_keepalives_count = 3;
		SET LOCAL client_connection_check_interval = '5s'`); err != nil {
		return 0, err
	}
	var locked bool
	if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", epgSyncLockKey).Scan(&locked); err != nil {
		return 0, fmt.Errorf("epg sync lock: %w", err)
	}
	if !locked {
		return 0, ErrEpgSyncInProgress
	}

	// Explicit columns: a copy of epg_programs would keep that table locked during the whole download
	if _, err := tx.Exec(`
		CREATE TEMP TABLE epg_new (
			channel_id INT, title TEXT, description TEXT, category TEXT, icon TEXT,
			start_time TIMESTAMPTZ, end_time TIMESTAMPTZ, lang TEXT
		) ON COMMIT DROP`); err != nil {
		return 0, fmt.Errorf("create epg_new: %w", err)
	}
	stmt, err := tx.Prepare(pq.CopyIn("epg_new",
		"channel_id", "title", "description", "category", "icon", "start_time", "end_time", "lang"))
	if err != nil {
		return 0, fmt.Errorf("copy epg_new: %w", err)
	}
	defer stmt.Close() // ends the COPY before the rollback when fill fails
	if err := fill(func(p *models.EpgProgram) error {
		_, err := stmt.Exec(p.ChannelID, p.Title, p.Description, p.Category, p.Icon, p.StartTime, p.EndTime, p.Lang)
		return err
	}); err != nil {
		return 0, err
	}
	if _, err := stmt.Exec(); err != nil {
		return 0, fmt.Errorf("copy epg_new: %w", err)
	}
	if err := stmt.Close(); err != nil {
		return 0, fmt.Errorf("copy epg_new: %w", err)
	}

	// Channel writes wait until the commit: a cascading channel delete would deadlock with the lines below
	if _, err := tx.Exec("LOCK TABLE channels IN SHARE MODE"); err != nil {
		return 0, fmt.Errorf("lock channels: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM epg_programs"); err != nil {
		return 0, fmt.Errorf("delete old epg: %w", err)
	}
	// JOIN: a channel can leave the playlist while the feed is being read
	res, err := tx.Exec(`
		INSERT INTO epg_programs (channel_id, title, description, category, icon, start_time, end_time, lang)
		SELECT n.channel_id, n.title, n.description, n.category, n.icon, n.start_time, n.end_time, n.lang
		FROM epg_new n JOIN channels c ON c.id = n.channel_id
		ORDER BY n.channel_id, n.start_time`)
	if err != nil {
		return 0, fmt.Errorf("insert epg: %w", err)
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if inserted == 0 {
		return 0, errors.New("the feed has no current or upcoming programmes for our channels, keeping the previous guide")
	}
	if _, err := tx.Exec("UPDATE config SET last_epg_sync = clock_timestamp() WHERE id = 1"); err != nil {
		return 0, fmt.Errorf("update last_epg_sync: %w", err)
	}
	return inserted, tx.Commit()
}

func (r *IPTVRepository) GetMoviesNowPlaying(limit, offset int) ([]*NowPlayingItem, int, error) {
	now := time.Now()

	const movieFilter = `
		  AND c.group_title NOT IN ('Взрослые')
		  AND (
		    c.group_title ILIKE '%кино%'
		    OR c.group_title ILIKE '%фильм%'
		    OR ep.category ILIKE '%фильм%'
		    OR ep.category ILIKE '%кино%'
		    OR ep.category ILIKE '%movie%'
		    OR ep.category ILIKE '%драма%'
		    OR ep.category ILIKE '%комедия%'
		    OR ep.category ILIKE '%боевик%'
		    OR ep.category ILIKE '%триллер%'
		    OR ep.category ILIKE '%детектив%'
		    OR ep.category ILIKE '%мелодрам%'
		    OR ep.category ILIKE '%фантаст%'
		    OR ep.category ILIKE '%ужас%'
		    OR ep.category ILIKE '%приключен%'
		    OR ep.category ILIKE '%сериал%'
		  )`

	var total int
	err := r.db.QueryRow(`
		SELECT COUNT(DISTINCT c.id)
		FROM epg_programs ep
		JOIN channels c ON c.id = ep.channel_id
		WHERE ep.start_time <= $1 AND ep.end_time > $1`+movieFilter, now).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	rows, err := r.db.Query(`
		SELECT DISTINCT ON (c.id)
		       c.id, c.name, c.group_title, c.logo_url, c.thumbnail_url,
		       ep.id, ep.channel_id, ep.title, ep.description, ep.category, ep.icon,
		       ep.start_time, ep.end_time, ep.lang
		FROM epg_programs ep
		JOIN channels c ON c.id = ep.channel_id
		WHERE ep.start_time <= $1 AND ep.end_time > $1`+movieFilter+`
		ORDER BY c.id, ep.start_time DESC`, now)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	type movieRow struct {
		item *NowPlayingItem
		hasIcon bool
	}
	var all []movieRow
	for rows.Next() {
		item := &NowPlayingItem{}
		p := &models.EpgProgram{}
		if err := rows.Scan(
			&item.ChannelID, &item.ChannelName, &item.GroupTitle, &item.LogoURL, &item.ThumbnailURL,
			&p.ID, &p.ChannelID, &p.Title, &p.Description, &p.Category, &p.Icon,
			&p.StartTime, &p.EndTime, &p.Lang,
		); err != nil {
			return nil, 0, err
		}
		item.Program = p
		hi := p.Icon != nil && *p.Icon != ""
		all = append(all, movieRow{item: item, hasIcon: hi})
	}

	// Sort: items with poster/icon first, then by start_time DESC (recently started first)
	for i := 0; i < len(all); i++ {
		for j := i + 1; j < len(all); j++ {
			swap := false
			if all[i].hasIcon != all[j].hasIcon {
				swap = !all[i].hasIcon && all[j].hasIcon
			} else {
				swap = all[i].item.Program.StartTime.Before(all[j].item.Program.StartTime)
			}
			if swap {
				all[i], all[j] = all[j], all[i]
			}
		}
	}

	if offset >= len(all) {
		return nil, total, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}

	items := make([]*NowPlayingItem, 0, end-offset)
	for _, r := range all[offset:end] {
		items = append(items, r.item)
	}
	return items, total, nil
}

func (r *IPTVRepository) UpdateEpgProgramIcon(programID int, iconURL string) error {
	_, err := r.db.Exec("UPDATE epg_programs SET icon = $1 WHERE id = $2", iconURL, programID)
	return err
}

func (r *IPTVRepository) DeleteOldEpgPrograms() (int64, error) {
	result, err := r.db.Exec("DELETE FROM epg_programs WHERE end_time < NOW() - INTERVAL '1 day'")
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (r *IPTVRepository) GetConfig() (playlistURL, epgURL string, err error) {
	err = r.db.QueryRow("SELECT playlist_url, epg_url FROM config WHERE id = 1").Scan(&playlistURL, &epgURL)
	return
}

func (r *IPTVRepository) UpsertConfig(playlistURL, epgURL string) error {
	_, err := r.db.Exec(`
		INSERT INTO config (id, playlist_url, epg_url) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET
			playlist_url = CASE WHEN $1 != '' THEN $1 ELSE config.playlist_url END,
			epg_url = CASE WHEN $2 != '' THEN $2 ELSE config.epg_url END`,
		playlistURL, epgURL)
	return err
}

func (r *IPTVRepository) UpdateSyncTime(field string) error {
	query := fmt.Sprintf("UPDATE config SET %s = NOW() WHERE id = 1", field)
	_, err := r.db.Exec(query)
	return err
}
