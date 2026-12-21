package repository

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/ClickHouse/clickhouse-go/v2"
	cl "github.com/zenstats/zenstats/internal/store/clickhouse"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
)

var (
	sessionsInstance *Sessions
)

type Sessions struct {
	conn clickhouse.Conn
}

func GetSessionsRepository() *Sessions {
	sessionOnce.Do(func() {
		conn := cl.GetConnection()
		if conn == nil {
			return
		}
		sessionsInstance = &Sessions{conn: conn}
	})
	return sessionsInstance
}

func (s *Sessions) BatchInsert(ctx context.Context, sessions []*models.Sessions) error {
	batchInsert, err := s.conn.PrepareBatch(ctx, `INSERT INTO sessions (
		"start", timestamp, session_id, version, sign, is_bounce,
		entry_page, exit_page, pageviews, events, duration,
		site_id, user_id, url, hostname, pathname,
		referrer, referrer_source, operating_system, screen_size,
		utm_medium, utm_source, utm_content, utm_term, utm_campaign,
		"entry_meta.key", "entry_meta.value",
		browser, browser_version, user_agent, operating_system_version,
		ipv4, country_code, continent_geoname_id, city_geoname_id, coordinates,
		ipv6, channel
	)`)
	if err != nil {
		slog.Error("prepare batch", "error", err)
		return fmt.Errorf("prepare batch: %w", err)
	}
	defer batchInsert.Abort()
	for _, session := range sessions {
		if session == nil || len(session.CountryCode) > 2 {
			return fmt.Errorf("invalid session row: country_code must fit FixedString(2)")
		}
		slog.Debug("insert session", "session", session)
		coordinates := []float64{session.Coordinates.Latitude, session.Coordinates.Longitude}

		err = batchInsert.Append(
			session.Start,
			session.Timestamp,
			session.SessionId,
			session.Version,
			session.Sign,
			session.IsBounce,
			session.EntryPage,
			session.ExitPage,
			session.PageViews,
			session.Events,
			session.Duration,

			session.SiteId,
			session.UserId,
			session.URL,
			session.HostName,
			session.PathName,
			session.Referrer,
			session.ReferrerSource,
			session.OperatingSystem,
			session.ScreenSize,
			session.UtmMedium,
			session.UtmSource,
			session.UtmContent,
			session.UtmTerm,
			session.UtmCampaign,
			session.EntryMetaKey,
			session.EntryMetaValue,
			session.Browser,
			session.BrowserVersion,
			session.UserAgent,
			session.OperatingSystemVersion,

			ipv4Column(session.IP),
			session.CountryCode,
			session.ContinentGeonameId,
			session.CityGeonameId,
			coordinates,

			ipv6Column(session.IP, session.IPv6),
			session.Channel,
		)

		if err != nil {
			// A successful Send must confirm every row in this logical batch.
			// In particular, never split a session tombstone from its new state.
			return fmt.Errorf("append session: %w", err)
		}
	}

	return batchInsert.Send()
}
