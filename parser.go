// Package parser implements the w_popularity Reddit adapter.
//
// Strategy: Reddit's public JSON API at https://www.reddit.com/user/<handle>/about.json
// (and /submitted.json) exposes karma + recent submissions without auth.
//
// Caveats:
//   - Reddit requires a non-default User-Agent or it 429s aggressively.
//     The default UA used here identifies as w_popularity/<host> and is
//     compliant with Reddit's API rules ("unique and descriptive UA").
//   - "Followers" doesn't map 1:1 onto a Reddit user. We use Reddit's
//     own personal-subreddit subscriber count (u/<user>) when available
//     (`subreddit.subscribers`); else total_karma as a proxy.
package parser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	shared "github.com/suenot/w-popularity-shared"
)

const defaultBaseURL = "https://www.reddit.com"
const defaultUserAgent = "w_popularity/1.0 (+https://github.com/suenot/w-popularity)"

// Config controls runtime behaviour.
type Config struct {
	HTTPClient  *http.Client
	HTTPTimeout time.Duration
	UserAgent   string
	// BaseURL overrides https://www.reddit.com. Test hook.
	BaseURL string
	// BearerToken is an optional Reddit OAuth bearer token. When set, the
	// parser routes to oauth.reddit.com instead of www.reddit.com (which
	// bumps the rate limit from 10 req/min anon to 100 req/min authed).
	// Not required for read-only scraping of public profiles.
	BearerToken string
}

func New(cfg Config) *RedditParser {
	if cfg.HTTPTimeout == 0 {
		cfg.HTTPTimeout = 15 * time.Second
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: cfg.HTTPTimeout}
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = defaultUserAgent
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &RedditParser{cfg: cfg}
}

type RedditParser struct{ cfg Config }

func (p *RedditParser) Platform() shared.Platform { return shared.PlatformReddit }

// --- API response shapes ---

type userAbout struct {
	Data struct {
		ID                  string  `json:"id"`
		Name                string  `json:"name"`
		TotalKarma          int64   `json:"total_karma"`
		LinkKarma           int64   `json:"link_karma"`
		CommentKarma        int64   `json:"comment_karma"`
		AwardeeKarma        int64   `json:"awardee_karma"`
		AwarderKarma        int64   `json:"awarder_karma"`
		CreatedUTC          float64 `json:"created_utc"`
		Verified            bool    `json:"verified"`
		HasVerifiedEmail    bool    `json:"has_verified_email"`
		IsEmployee          bool    `json:"is_employee"`
		IsGold              bool    `json:"is_gold"`
		IsMod               bool    `json:"is_mod"`
		IconImg             string  `json:"icon_img"`
		Subreddit           struct {
			Subscribers     int64  `json:"subscribers"`
			DisplayName     string `json:"display_name"`
			PublicDesc      string `json:"public_description"`
			SubredditType   string `json:"subreddit_type"`
		} `json:"subreddit"`
	} `json:"data"`
}

type listing struct {
	Data struct {
		Children []struct {
			Kind string `json:"kind"`
			Data struct {
				ID          string  `json:"id"`
				Name        string  `json:"name"`
				Title       string  `json:"title"`
				Permalink   string  `json:"permalink"`
				URL         string  `json:"url"`
				Score       int64   `json:"score"`
				Ups         int64   `json:"ups"`
				NumComments int64   `json:"num_comments"`
				CreatedUTC  float64 `json:"created_utc"`
				Subreddit   string  `json:"subreddit"`
				NSFW        bool    `json:"over_18"`
			} `json:"data"`
		} `json:"children"`
		After string `json:"after"`
	} `json:"data"`
}

// FetchChannel returns one snapshot for the Reddit user `handle`. Followers
// = personal-subreddit subscribers if exposed, else total karma.
func (p *RedditParser) FetchChannel(ctx context.Context, handle string) (shared.ChannelSnapshot, error) {
	h := normalizeHandle(handle)
	u := fmt.Sprintf("%s/user/%s/about.json?raw_json=1", p.cfg.BaseURL, url.PathEscape(h))

	var ab userAbout
	if err := p.getJSON(ctx, u, &ab); err != nil {
		return shared.ChannelSnapshot{}, err
	}

	followers := ab.Data.Subreddit.Subscribers
	if followers == 0 {
		// No personal-subreddit subscribers → karma is the closest "audience" proxy.
		followers = ab.Data.TotalKarma
	}

	raw := map[string]interface{}{
		"id":             ab.Data.ID,
		"name":           ab.Data.Name,
		"total_karma":    ab.Data.TotalKarma,
		"link_karma":     ab.Data.LinkKarma,
		"comment_karma":  ab.Data.CommentKarma,
		"awardee_karma":  ab.Data.AwardeeKarma,
		"awarder_karma":  ab.Data.AwarderKarma,
		"verified_email": ab.Data.HasVerifiedEmail,
		"is_gold":        ab.Data.IsGold,
		"is_mod":         ab.Data.IsMod,
		"is_employee":    ab.Data.IsEmployee,
	}
	if ab.Data.CreatedUTC > 0 {
		raw["created_utc"] = int64(ab.Data.CreatedUTC)
	}
	if ab.Data.IconImg != "" {
		raw["icon_img"] = ab.Data.IconImg
	}
	if ab.Data.Subreddit.DisplayName != "" {
		raw["user_subreddit"] = ab.Data.Subreddit.DisplayName
		raw["user_subreddit_subscribers"] = ab.Data.Subreddit.Subscribers
	}
	if ab.Data.Subreddit.PublicDesc != "" {
		raw["bio"] = ab.Data.Subreddit.PublicDesc
	}

	return shared.ChannelSnapshot{
		Platform:   shared.PlatformReddit,
		Handle:     h,
		URL:        "https://www.reddit.com/user/" + h,
		FetchedAt:  time.Now().UTC(),
		Followers:  followers,
		PostsCount: 0, // Reddit doesn't expose lifetime post count via /about.
		TotalLikes: ab.Data.TotalKarma,
		Raw:        raw,
	}, nil
}

// FetchRecentPosts pulls /user/<handle>/submitted.json (last 50 submissions).
func (p *RedditParser) FetchRecentPosts(ctx context.Context, handle string, since time.Time) ([]shared.PostSnapshot, error) {
	h := normalizeHandle(handle)
	u := fmt.Sprintf("%s/user/%s/submitted.json?limit=50&raw_json=1", p.cfg.BaseURL, url.PathEscape(h))

	var l listing
	if err := p.getJSON(ctx, u, &l); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	out := make([]shared.PostSnapshot, 0, len(l.Data.Children))
	for _, child := range l.Data.Children {
		d := child.Data
		if d.ID == "" {
			continue
		}
		published := time.Time{}
		if d.CreatedUTC > 0 {
			published = time.Unix(int64(d.CreatedUTC), 0).UTC()
		}
		if !since.IsZero() && !published.IsZero() && published.Before(since) {
			continue
		}
		permalink := d.Permalink
		if permalink == "" {
			permalink = "/r/" + d.Subreddit + "/comments/" + d.ID
		}
		raw := map[string]interface{}{"subreddit": d.Subreddit, "title": d.Title}
		if d.NSFW {
			raw["nsfw"] = true
		}
		out = append(out, shared.PostSnapshot{
			Platform:      shared.PlatformReddit,
			ChannelHandle: h,
			PostID:        d.ID,
			URL:           "https://www.reddit.com" + permalink,
			Kind:          shared.PostKindPost,
			PublishedAt:   published,
			FetchedAt:     now,
			Likes:         d.Score,
			Comments:      d.NumComments,
			Raw:           raw,
		})
	}
	return out, nil
}

// --- helpers ---

func normalizeHandle(h string) string {
	h = strings.TrimSpace(h)
	h = strings.TrimPrefix(h, "@")
	h = strings.TrimPrefix(h, "u/")
	h = strings.TrimPrefix(h, "/u/")
	return strings.TrimRight(h, "/")
}

func (p *RedditParser) getJSON(ctx context.Context, u string, dst interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("reddit: %w: %v", shared.ErrTransient, err)
	}
	req.Header.Set("User-Agent", p.cfg.UserAgent)
	req.Header.Set("Accept", "application/json")
	if p.cfg.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.BearerToken)
	}

	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("reddit: %w", ctxErr)
		}
		return fmt.Errorf("reddit: %w: %v", shared.ErrTransient, err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone:
		return fmt.Errorf("reddit: %w (http %d)", shared.ErrNotFound, resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("reddit: %w (http 429)", shared.ErrRateLimited)
	case resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("reddit: %w (http %d)", shared.ErrAuth, resp.StatusCode)
	case resp.StatusCode >= 500:
		return fmt.Errorf("reddit: %w: http %d", shared.ErrTransient, resp.StatusCode)
	case resp.StatusCode >= 400:
		return fmt.Errorf("reddit: %w: http %d", shared.ErrTransient, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return fmt.Errorf("reddit: %w: %v", shared.ErrTransient, err)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("reddit: %w: invalid JSON: %v", shared.ErrTransient, err)
	}
	return nil
}

// Compile-time interface assertion.
var _ shared.Parser = (*RedditParser)(nil)

// keep errors imported (for downstream type assertions on the wrapped sentinels)
var _ = errors.Is
