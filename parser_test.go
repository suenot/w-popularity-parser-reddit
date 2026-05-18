package parser

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	shared "github.com/suenot/w-popularity-shared"
)

func newParser(srv *httptest.Server) *RedditParser {
	return New(Config{BaseURL: srv.URL})
}

const aboutJSON = `{
  "data": {
    "id": "abc123",
    "name": "suenot",
    "total_karma": 8,
    "link_karma": 1,
    "comment_karma": 7,
    "awardee_karma": 0,
    "awarder_karma": 0,
    "created_utc": 1396455146,
    "verified": true,
    "has_verified_email": true,
    "is_gold": false,
    "is_mod": false,
    "is_employee": false,
    "icon_img": "https://example.com/avatar.png",
    "subreddit": {
      "subscribers": 5,
      "display_name": "u_suenot",
      "public_description": "test bio",
      "subreddit_type": "user"
    }
  }
}`

const submittedJSON = `{
  "data": {
    "children": [
      {"kind":"t3","data":{"id":"p1","name":"t3_p1","title":"hello","permalink":"/r/golang/comments/p1/hello/","url":"https://www.reddit.com/r/golang/comments/p1/","score":10,"ups":10,"num_comments":2,"created_utc":1700000000,"subreddit":"golang","over_18":false}},
      {"kind":"t3","data":{"id":"p2","name":"t3_p2","title":"world","permalink":"/r/rust/comments/p2/world/","url":"https://www.reddit.com/r/rust/comments/p2/","score":3,"ups":3,"num_comments":0,"created_utc":1500000000,"subreddit":"rust","over_18":false}}
    ],
    "after": null
  }
}`

func TestFetchChannel_Happy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/user/suenot/about.json") {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if !strings.Contains(r.Header.Get("User-Agent"), "w_popularity") {
			t.Fatalf("missing user-agent")
		}
		_, _ = w.Write([]byte(aboutJSON))
	}))
	defer srv.Close()

	snap, err := newParser(srv).FetchChannel(context.Background(), "suenot")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Platform != shared.PlatformReddit {
		t.Fatalf("platform: %s", snap.Platform)
	}
	if snap.Followers != 5 { // subreddit subs preferred over karma
		t.Fatalf("followers: %d", snap.Followers)
	}
	if snap.TotalLikes != 8 {
		t.Fatalf("total_likes: %d", snap.TotalLikes)
	}
	if snap.Raw["total_karma"].(int64) != 8 {
		t.Fatalf("raw total_karma: %v", snap.Raw["total_karma"])
	}
	if snap.Raw["bio"] != "test bio" {
		t.Fatalf("raw bio: %v", snap.Raw["bio"])
	}
}

func TestFetchChannel_KarmaFallback(t *testing.T) {
	// subscribers=0 should fall back to total_karma
	body := strings.Replace(aboutJSON, `"subscribers": 5`, `"subscribers": 0`, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	snap, err := newParser(srv).FetchChannel(context.Background(), "suenot")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Followers != 8 {
		t.Fatalf("expected karma=8 fallback, got %d", snap.Followers)
	}
}

func TestFetchChannel_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := newParser(srv).FetchChannel(context.Background(), "ghost")
	if !errors.Is(err, shared.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestFetchChannel_RateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	_, err := newParser(srv).FetchChannel(context.Background(), "any")
	if !errors.Is(err, shared.ErrRateLimited) {
		t.Fatalf("want ErrRateLimited, got %v", err)
	}
}

func TestFetchRecentPosts_SinceFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/submitted.json") {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(submittedJSON))
	}))
	defer srv.Close()

	// since = 2021-01-01 → drops p2 (created 2017-07-14), keeps p1 (created 2023-11-14)
	since := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	posts, err := newParser(srv).FetchRecentPosts(context.Background(), "suenot", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(posts) != 1 {
		t.Fatalf("expected 1 post after since-filter, got %d (%+v)", len(posts), posts)
	}
	if posts[0].PostID != "p1" {
		t.Fatalf("expected p1, got %s", posts[0].PostID)
	}
	if posts[0].Likes != 10 || posts[0].Comments != 2 {
		t.Fatalf("engagement mismatch: %+v", posts[0])
	}
	if posts[0].URL != "https://www.reddit.com/r/golang/comments/p1/hello/" {
		t.Fatalf("url: %s", posts[0].URL)
	}
}

func TestNormalizeHandle(t *testing.T) {
	cases := map[string]string{
		"suenot":    "suenot",
		"@suenot":   "suenot",
		"u/suenot":  "suenot",
		"/u/suenot": "suenot",
		"suenot/":   "suenot",
	}
	for in, want := range cases {
		if got := normalizeHandle(in); got != want {
			t.Errorf("normalizeHandle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPlatform(t *testing.T) {
	if New(Config{}).Platform() != shared.PlatformReddit {
		t.Fatal("platform mismatch")
	}
}
