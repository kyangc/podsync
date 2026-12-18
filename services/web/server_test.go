package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mxpv/podsync/pkg/db"
	"github.com/mxpv/podsync/pkg/fs"
	"github.com/mxpv/podsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockFileSystem struct{}

func (m *mockFileSystem) Open(name string) (http.File, error) {
	return nil, http.ErrMissingFile
}

type stubMediaLifecycle struct {
	existing map[string]bool
	checked  []string
	deleted  []string
}

func (s *stubMediaLifecycle) Exists(key string) (bool, error) {
	s.checked = append(s.checked, key)
	return s.existing[key], nil
}

func (s *stubMediaLifecycle) Delete(key string) error {
	s.deleted = append(s.deleted, key)
	delete(s.existing, key)
	return nil
}

func TestServerPathPrefix(t *testing.T) {
	tmpDir := t.TempDir()
	storage, err := fs.NewLocal(tmpDir, false, false)
	require.NoError(t, err)

	_, err = storage.Create(context.Background(), "example.xml", bytes.NewReader([]byte("feed content")))
	require.NoError(t, err)
	_, err = storage.Create(context.Background(), "example/episode.mp3", bytes.NewReader([]byte("audio content")))
	require.NoError(t, err)

	srv := New(Config{Port: 8080, Path: "podcasts"}, storage, nil)

	tests := []struct {
		name   string
		path   string
		status int
		body   string
	}{
		{
			name:   "feed under configured path",
			path:   "/podcasts/example.xml",
			status: http.StatusOK,
			body:   "feed content",
		},
		{
			name:   "episode under configured path",
			path:   "/podcasts/example/episode.mp3",
			status: http.StatusOK,
			body:   "audio content",
		},
		{
			name:   "file outside configured path",
			path:   "/example.xml",
			status: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.status, rec.Code)
			if tt.body != "" {
				assert.Equal(t, tt.body, rec.Body.String())
			}
		})
	}
}

func TestDebugEndpointDisabledByDefault(t *testing.T) {
	cfg := Config{
		Port: 8080,
		Path: "feeds",
	}

	srv := New(cfg, &mockFileSystem{}, nil)

	req := httptest.NewRequest(http.MethodGet, "/debug/vars", nil)
	rec := httptest.NewRecorder()

	srv.Handler.ServeHTTP(rec, req)

	// Should return 404 when debug endpoints are disabled
	assert.Equal(t, http.StatusNotFound, rec.Code)
	// Should NOT contain expvar data
	assert.False(t, strings.Contains(rec.Body.String(), "cmdline"))
}

func TestRemoteMediaLifecycleHeadReportsExistingLinkWhenAuthorized(t *testing.T) {
	links := &stubMediaLifecycle{existing: map[string]bool{
		"audio/feed/episode-token.mp3": true,
	}}
	srv := New(
		Config{Port: 8080, Path: "feeds"},
		&mockFileSystem{},
		nil,
		WithMediaLifecycle(links, "secret"),
	)
	req := httptest.NewRequest(http.MethodHead, "/api/remote-media/audio/feed/episode-token.mp3", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()

	srv.Handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, []string{"audio/feed/episode-token.mp3"}, links.checked)
}

func TestRemoteMediaLifecycleDeleteRequiresAuthorizationAndIsIdempotent(t *testing.T) {
	const key = "audio/feed/episode-token.mp3"
	links := &stubMediaLifecycle{existing: map[string]bool{key: true}}
	srv := New(
		Config{Port: 8080, Path: "feeds"},
		&mockFileSystem{},
		nil,
		WithMediaLifecycle(links, "secret"),
	)

	unauthorized := httptest.NewRequest(http.MethodDelete, "/api/remote-media/"+key, nil)
	unauthorizedResponse := httptest.NewRecorder()
	srv.Handler.ServeHTTP(unauthorizedResponse, unauthorized)
	assert.Equal(t, http.StatusUnauthorized, unauthorizedResponse.Code)
	assert.True(t, links.existing[key])
	assert.Empty(t, links.deleted)

	for range 2 {
		req := httptest.NewRequest(http.MethodDelete, "/api/remote-media/"+key, nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()

		srv.Handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNoContent, rec.Code)
	}
	assert.Equal(t, []string{key, key}, links.deleted)
	assert.False(t, links.existing[key])
}

func TestDebugEndpointEnabledWhenConfigured(t *testing.T) {
	cfg := Config{
		Port:           8080,
		Path:           "feeds",
		DebugEndpoints: true,
	}

	srv := New(cfg, &mockFileSystem{}, nil)

	req := httptest.NewRequest(http.MethodGet, "/debug/vars", nil)
	rec := httptest.NewRecorder()

	srv.Handler.ServeHTTP(rec, req)

	// Should return 200 and JSON content when debug endpoints are enabled
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	// Verify it contains expvar data (cmdline is always present)
	assert.True(t, strings.Contains(rec.Body.String(), "cmdline"))
}

func TestNoIndexDisabledByDefault(t *testing.T) {
	cfg := Config{
		Port: 8080,
		Path: "feeds",
	}

	srv := New(cfg, &mockFileSystem{}, nil)

	// robots.txt should return 404 when disabled
	req := httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// X-Robots-Tag header should not be present on feed requests
	req = httptest.NewRequest(http.MethodGet, "/feeds/test.xml", nil)
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Empty(t, rec.Header().Get("X-Robots-Tag"))
}

func TestNoIndexEnabledWhenConfigured(t *testing.T) {
	cfg := Config{
		Port:    8080,
		Path:    "feeds",
		NoIndex: true,
	}

	srv := New(cfg, &mockFileSystem{}, nil)

	// robots.txt should return disallow all
	req := httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/plain", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Body.String(), "User-agent: *")
	assert.Contains(t, rec.Body.String(), "Disallow: /")

	// X-Robots-Tag header should be present on all responses
	req = httptest.NewRequest(http.MethodGet, "/feeds/test.xml", nil)
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, "noindex, nofollow", rec.Header().Get("X-Robots-Tag"))
}

func TestNoListingDisabledByDefault(t *testing.T) {
	tmpDir := t.TempDir()

	// Create storage with NoListing disabled (default)
	storage, err := fs.NewLocal(tmpDir, false, false)
	require.NoError(t, err)

	// Create a file inside a subdirectory
	_, err = storage.Create(context.Background(), "feeds/episode.mp3", bytes.NewReader([]byte("audio content")))
	require.NoError(t, err)

	cfg := Config{
		Port: 8080,
		Path: "",
	}

	srv := New(cfg, storage, nil)

	// Accessing a directory should return 200 with directory listing
	req := httptest.NewRequest(http.MethodGet, "/feeds/", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "episode.mp3")

	// Accessing root should also return 200 with directory listing
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "feeds")

	// Accessing a file should work
	req = httptest.NewRequest(http.MethodGet, "/feeds/episode.mp3", nil)
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "audio content", rec.Body.String())
}

func TestNoListingEnabledWhenConfigured(t *testing.T) {
	tmpDir := t.TempDir()

	storage, err := fs.NewLocal(tmpDir, false, true)
	require.NoError(t, err)

	// Create a file inside a subdirectory
	_, err = storage.Create(context.Background(), "feeds/episode.mp3", bytes.NewReader([]byte("audio content")))
	require.NoError(t, err)

	cfg := Config{
		Port: 8080,
		Path: "",
	}

	srv := New(cfg, storage, nil)

	// Accessing a directory should return 404
	req := httptest.NewRequest(http.MethodGet, "/feeds/", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Accessing root should also return 404
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Accessing a file should still work
	req = httptest.NewRequest(http.MethodGet, "/feeds/episode.mp3", nil)
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "audio content", rec.Body.String())
}

func TestHealthEndpointDetectsFailedDownloadWithBuilderFeedIdentity(t *testing.T) {
	database, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.NoError(t, database.AddFeed(context.Background(), "youtube-feed", &model.Feed{
		UpdatedAt: time.Now().UTC(),
		Episodes: []*model.Episode{{
			ID: "episode", PubDate: time.Now().UTC(), Status: model.EpisodeError,
		}},
	}))
	server := New(Config{}, &mockFileSystem{}, database)
	response := httptest.NewRecorder()
	server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	var status HealthStatus
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	assert.Equal(t, "unhealthy", status.Status)
	assert.Equal(t, 1, status.FailedEpisodes)

	require.NoError(t, database.RecordFeedUpdateSuccess(context.Background(), "youtube-feed", time.Now()))
	response = httptest.NewRecorder()
	server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusOK, response.Code)
	status = HealthStatus{}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	assert.Equal(t, "degraded", status.Status)
	assert.Equal(t, 1, status.FailedEpisodes)

	require.NoError(t, database.UpdateEpisode("youtube-feed", "episode", func(episode *model.Episode) error {
		episode.Status = model.EpisodeDownloaded
		return nil
	}))
	response = httptest.NewRecorder()
	server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusOK, response.Code)
	status = HealthStatus{}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	assert.Equal(t, "healthy", status.Status)
	assert.Equal(t, 0, status.FailedEpisodes)
}

func TestHealthEndpointFailedEpisodesThreshold(t *testing.T) {
	now := time.Now().UTC()
	db := &healthDB{
		feeds: []*model.Feed{
			{ID: "recent", LastSuccessfulUpdate: now.Add(-15 * time.Minute)},
		},
		episodes: map[string][]*model.Episode{
			"recent": {
				{ID: "ep-1", PubDate: now.Add(-1 * time.Hour), Status: model.EpisodeError},
				{ID: "ep-2", PubDate: now.Add(-2 * time.Hour), Status: model.EpisodeError},
			},
		},
	}

	srv := New(Config{
		Port:                    8080,
		Path:                    "feeds",
		HealthMaxFailedEpisodes: 3,
	}, &mockFileSystem{}, db)

	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var status HealthStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.Equal(t, "degraded", status.Status)
	assert.Equal(t, 2, status.FailedEpisodes)
	assert.Equal(t, 3, status.MaxFailedEpisodes)

	db.episodes["recent"] = append(db.episodes["recent"], &model.Episode{
		ID: "ep-3", PubDate: now.Add(-30 * time.Minute), Status: model.EpisodeError,
	})

	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	status = HealthStatus{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.Equal(t, "unhealthy", status.Status)
	assert.Equal(t, 3, status.FailedEpisodes)
	assert.Equal(t, 3, status.MaxFailedEpisodes)
	assert.Contains(t, status.Message, "threshold 3")
}

func TestHealthEndpointStaleFeedTakesPrecedenceOverDegraded(t *testing.T) {
	now := time.Now().UTC()
	db := &healthDB{
		feeds: []*model.Feed{
			{ID: "stale", UpdatedAt: now, LastSuccessfulUpdate: now.Add(-3 * time.Hour)},
		},
		episodes: map[string][]*model.Episode{
			"stale": {
				{ID: "ep-1", PubDate: now.Add(-30 * time.Minute), Status: model.EpisodeError},
			},
		},
	}

	srv := New(Config{
		Port:             8080,
		Path:             "feeds",
		HealthMaxFeedAge: 2 * time.Hour,
	}, &mockFileSystem{}, db)

	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	var status HealthStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.Equal(t, "unhealthy", status.Status)
	assert.Equal(t, 1, status.FailedEpisodes)
	assert.Contains(t, status.Message, "latest successful feed update is older")
}

func TestHealthEndpointRejectsDiscoveryWithoutCompletedFeedUpdate(t *testing.T) {
	database := &healthDB{feeds: []*model.Feed{{ID: "discovered", UpdatedAt: time.Now().UTC()}}}
	srv := New(Config{}, &mockFileSystem{}, database)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestHealthEndpointHealthyWithRecentFeedUpdate(t *testing.T) {
	db := &healthDB{
		feeds: []*model.Feed{
			{ID: "recent", LastSuccessfulUpdate: time.Now().UTC().Add(-1 * time.Hour)},
		},
	}

	srv := New(Config{Port: 8080, Path: "feeds"}, &mockFileSystem{}, db)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var status HealthStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.Equal(t, "healthy", status.Status)
	require.NotNil(t, status.LastFeedUpdate)
	assert.EqualValues(t, int64((24 * time.Hour).Seconds()), status.MaxFeedAgeSeconds)
	assert.Positive(t, status.StaleFeedAgeSeconds)
}

func TestHealthEndpointUnhealthyWithStaleFeedUpdate(t *testing.T) {
	db := &healthDB{
		feeds: []*model.Feed{
			{ID: "stale", UpdatedAt: time.Now().UTC(), LastSuccessfulUpdate: time.Now().UTC().Add(-3 * time.Hour)},
		},
	}

	srv := New(Config{
		Port:             8080,
		Path:             "feeds",
		HealthMaxFeedAge: 2 * time.Hour,
	}, &mockFileSystem{}, db)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	var status HealthStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.Equal(t, "unhealthy", status.Status)
	assert.Contains(t, status.Message, "latest successful feed update is older")
	require.NotNil(t, status.LastFeedUpdate)
	assert.EqualValues(t, int64((2 * time.Hour).Seconds()), status.MaxFeedAgeSeconds)
	assert.GreaterOrEqual(t, status.StaleFeedAgeSeconds, int64((3 * time.Hour).Seconds()))
}

func TestHealthEndpointUnhealthyWithoutFeedUpdates(t *testing.T) {
	srv := New(Config{Port: 8080, Path: "feeds"}, &mockFileSystem{}, &healthDB{})

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	var status HealthStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	assert.Equal(t, "unhealthy", status.Status)
	assert.Equal(t, "no successful feed updates recorded", status.Message)
	assert.Nil(t, status.LastFeedUpdate)
}

type healthDB struct {
	feeds    []*model.Feed
	episodes map[string][]*model.Episode
	walkErr  error
}

func (h *healthDB) Close() error { return nil }

func (h *healthDB) Version() (int, error) { return 1, nil }

func (h *healthDB) AddFeed(context.Context, string, *model.Feed) error {
	return errors.New("not implemented")
}
func (h *healthDB) RecordFeedUpdateSuccess(context.Context, string, time.Time) error {
	return errors.New("not implemented")
}

func (h *healthDB) GetFeed(context.Context, string) (*model.Feed, error) {
	return nil, errors.New("not implemented")
}

func (h *healthDB) WalkFeeds(_ context.Context, cb func(feed *model.Feed) error) error {
	if h.walkErr != nil {
		return h.walkErr
	}
	for _, feed := range h.feeds {
		if err := cb(feed); err != nil {
			return err
		}
	}
	return nil
}

func (h *healthDB) DeleteFeed(context.Context, string) error {
	return errors.New("not implemented")
}

func (h *healthDB) GetEpisode(context.Context, string, string) (*model.Episode, error) {
	return nil, errors.New("not implemented")
}

func (h *healthDB) UpdateEpisode(string, string, func(episode *model.Episode) error) error {
	return errors.New("not implemented")
}

func (h *healthDB) DeleteEpisode(string, string) error {
	return errors.New("not implemented")
}

func (h *healthDB) WalkEpisodes(_ context.Context, feedID string, cb func(episode *model.Episode) error) error {
	for _, episode := range h.episodes[feedID] {
		if err := cb(episode); err != nil {
			return err
		}
	}
	return nil
}
