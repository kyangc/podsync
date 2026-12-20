package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mxpv/podsync/pkg/builder"
	"github.com/mxpv/podsync/pkg/db"
	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/model"
	"github.com/mxpv/podsync/pkg/ytdl"
)

func TestProviderKeyAllowsBilibiliWithoutConfiguredToken(t *testing.T) {
	manager := &Manager{
		keys: map[model.Provider]feed.KeyProvider{},
	}

	key, err := manager.providerKey(model.ProviderBilibili)

	require.NoError(t, err)
	require.Empty(t, key)
}

func TestProviderKeyStillRequiresTokenForOtherProviders(t *testing.T) {
	manager := &Manager{
		keys: map[model.Provider]feed.KeyProvider{},
	}

	_, err := manager.providerKey(model.ProviderYoutube)

	require.Error(t, err)
}

func TestSetFeedsReplacesFeedSnapshot(t *testing.T) {
	manager := &Manager{feeds: map[string]*feed.Config{
		"old": {ID: "old"},
	}}

	manager.SetFeeds(map[string]*feed.Config{
		"new": {ID: "new"},
	})

	snapshot := manager.feedSnapshot()
	require.NotContains(t, snapshot, "old")
	require.Contains(t, snapshot, "new")
	require.Equal(t, "new", snapshot["new"].ID)
}

func TestFeedSnapshotDoesNotExposeInternalMap(t *testing.T) {
	manager := &Manager{feeds: map[string]*feed.Config{
		"feed": {ID: "feed"},
	}}

	snapshot := manager.feedSnapshot()
	delete(snapshot, "feed")

	_, ok := manager.Feed("feed")
	require.True(t, ok)
}

func TestFeedReturnsCurrentFeedAndRejectsRemovedFeed(t *testing.T) {
	manager := &Manager{feeds: map[string]*feed.Config{
		"old": {ID: "old"},
	}}
	manager.SetFeeds(map[string]*feed.Config{
		"new": {ID: "new"},
	})

	_, ok := manager.Feed("old")
	require.False(t, ok)
	feedConfig, ok := manager.Feed("new")
	require.True(t, ok)
	require.Equal(t, "new", feedConfig.ID)
}

func TestEnqueueRemotePublishTaskNoopsWithoutOutbox(t *testing.T) {
	manager := &Manager{}

	err := manager.enqueueRemotePublishTask(context.Background(), testFeedConfig(), testEpisode(), "feed/episode.mp3", 123)

	require.NoError(t, err)
}

func TestEnqueueRemotePublishTaskRecordsProviderAndEpisodeMetadata(t *testing.T) {
	outbox := &recordingRemoteOutbox{}
	manager := &Manager{remotePublishOutbox: outbox}
	episode := testEpisode()

	err := manager.enqueueRemotePublishTask(context.Background(), testFeedConfig(), episode, "feed/episode.mp3", 123)

	require.NoError(t, err)
	require.Len(t, outbox.tasks, 1)
	task := outbox.tasks[0]
	require.Equal(t, "feed", task.FeedID)
	require.Equal(t, model.ProviderYoutube, task.Provider)
	require.Equal(t, "episode", task.LocalEpisodeID)
	require.Equal(t, "episode", task.SourceEpisodeID)
	require.Equal(t, "feed/episode.mp3", task.MediaPath)
	require.EqualValues(t, 123, task.Size)
	require.Equal(t, episode.Title, task.Title)
	require.Equal(t, episode.Description, task.Description)
	require.Equal(t, episode.Thumbnail, task.Thumbnail)
	require.Equal(t, episode.Duration, task.Duration)
	require.Equal(t, episode.VideoURL, task.SourceURL)
	require.Equal(t, episode.PubDate, task.PublishedAt)
}

func TestEnqueueRemotePublishTaskReturnsProviderParseError(t *testing.T) {
	outbox := &recordingRemoteOutbox{}
	manager := &Manager{remotePublishOutbox: outbox}
	feedConfig := testFeedConfig()
	feedConfig.URL = "://bad"

	err := manager.enqueueRemotePublishTask(context.Background(), feedConfig, testEpisode(), "feed/episode.mp3", 123)

	require.Error(t, err)
	require.Zero(t, outbox.calls)
}

func TestEnqueueRemotePublishTaskReturnsOutboxError(t *testing.T) {
	wantErr := errors.New("outbox unavailable")
	manager := &Manager{remotePublishOutbox: &recordingRemoteOutbox{err: wantErr}}

	err := manager.enqueueRemotePublishTask(context.Background(), testFeedConfig(), testEpisode(), "feed/episode.mp3", 123)

	require.ErrorIs(t, err, wantErr)
}

func TestDownloadEpisodesEnqueuesAfterExistingMediaMarkedDownloaded(t *testing.T) {
	db := &hookDB{}
	outbox := &recordingRemoteOutbox{dbUpdated: func() bool { return db.updated }}
	manager := &Manager{
		db:                  db,
		fs:                  &hookFS{existingSize: 321},
		remotePublishOutbox: outbox,
	}

	err := manager.downloadEpisodes(context.Background(), testFeedConfig(), []*model.Episode{testEpisode()})

	require.NoError(t, err)
	require.Len(t, outbox.tasks, 1)
	require.Equal(t, []bool{true}, outbox.updatedAtCall)
	require.Equal(t, "feed/episode.mp3", outbox.tasks[0].MediaPath)
	require.EqualValues(t, 321, outbox.tasks[0].Size)
}

func TestDownloadEpisodesEnqueuesAfterNewDownloadMarkedDownloaded(t *testing.T) {
	db := &hookDB{}
	outbox := &recordingRemoteOutbox{dbUpdated: func() bool { return db.updated }}
	storage := &hookFS{}
	manager := &Manager{
		downloader:          hookDownloader{body: "audio"},
		db:                  db,
		fs:                  storage,
		remotePublishOutbox: outbox,
	}

	err := manager.downloadEpisodes(context.Background(), testFeedConfig(), []*model.Episode{testEpisode()})

	require.NoError(t, err)
	require.Equal(t, "feed/episode.mp3", storage.createdPath)
	require.Len(t, outbox.tasks, 1)
	require.Equal(t, []bool{true}, outbox.updatedAtCall)
	require.Equal(t, "feed/episode.mp3", outbox.tasks[0].MediaPath)
	require.EqualValues(t, len("audio"), outbox.tasks[0].Size)
}

func TestDownloadEpisodesIgnoresRemotePublishEnqueueError(t *testing.T) {
	manager := &Manager{
		db:                  &hookDB{},
		fs:                  &hookFS{existingSize: 321},
		remotePublishOutbox: &recordingRemoteOutbox{err: errors.New("outbox unavailable")},
	}

	err := manager.downloadEpisodes(context.Background(), testFeedConfig(), []*model.Episode{testEpisode()})

	require.NoError(t, err)
	require.Equal(t, 1, manager.remotePublishOutbox.(*recordingRemoteOutbox).calls)
}

func TestDownloadEpisodesDoesNotEnqueueWhenLocalUpdateFails(t *testing.T) {
	outbox := &recordingRemoteOutbox{}
	manager := &Manager{
		db:                  &hookDB{fail: errors.New("db unavailable")},
		fs:                  &hookFS{existingSize: 321},
		remotePublishOutbox: outbox,
	}

	err := manager.downloadEpisodes(context.Background(), testFeedConfig(), []*model.Episode{testEpisode()})

	require.Error(t, err)
	require.Zero(t, outbox.calls)
}

func TestUpdateRecordsFeedUpdateFailureEvent(t *testing.T) {
	sink := &recordingEventSink{}
	manager := &Manager{remoteEventSink: sink}
	feedConfig := testFeedConfig()
	feedConfig.URL = "://bad"

	err := manager.Update(context.Background(), feedConfig)

	require.Error(t, err)
	require.Len(t, sink.events, 2)
	assert.Equal(t, model.RemoteEventFeedUpdateStarted, sink.events[0].Type)
	assert.Equal(t, model.RemoteEventFeedUpdateFailed, sink.events[1].Type)
	assert.Equal(t, model.RemoteEventError, sink.events[1].Level)
	assert.Contains(t, sink.events[1].ErrorDetail, "update failed")
}

func TestUpdatePublicationCheckpointSurvivesDiscoveryAndFailedPublication(t *testing.T) {
	ctx := context.Background()
	database, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	config := testFeedConfig()
	config.URL = "https://space.bilibili.com/10835521"
	result := testFeedResult()
	result.Episodes = nil
	result.UpdatedAt = time.Now().UTC()
	storage := &hookFS{createErrFor: "feed.xml"}
	manager := &Manager{
		db: database, fs: storage, feeds: map[string]*feed.Config{config.ID: config},
		keys: map[model.Provider]feed.KeyProvider{},
		builderFactory: func(context.Context, model.Provider, string, Downloader) (builder.Builder, error) {
			return fakeFeedBuilder{result: result}, nil
		},
	}
	for _, failedFile := range []string{"feed.xml", "podsync.opml"} {
		storage.createErrFor = failedFile
		require.ErrorContains(t, manager.Update(ctx, config), "publication unavailable")
		stored, err := database.GetFeed(ctx, config.ID)
		require.NoError(t, err)
		assert.False(t, stored.UpdatedAt.IsZero())
		assert.True(t, stored.LastSuccessfulUpdate.IsZero())
	}
	storage.createErrFor = ""
	require.NoError(t, manager.Update(ctx, config))
	stored, err := database.GetFeed(ctx, config.ID)
	require.NoError(t, err)
	require.False(t, stored.LastSuccessfulUpdate.IsZero())
	completed := stored.LastSuccessfulUpdate
	storage.createErrFor = "feed.xml"
	require.Error(t, manager.Update(ctx, config))
	stored, err = database.GetFeed(ctx, config.ID)
	require.NoError(t, err)
	assert.Equal(t, completed, stored.LastSuccessfulUpdate)
}

func TestUpdateRecordsFeedUpdateStartedAndFinishedEvents(t *testing.T) {
	sink := &recordingEventSink{}
	manager := &Manager{remoteEventSink: sink}

	manager.recordFeedUpdateStarted("feed")
	manager.recordFeedUpdateDone("feed", nil)

	require.Len(t, sink.events, 2)
	assert.Equal(t, model.RemoteEventFeedUpdateStarted, sink.events[0].Type)
	assert.Equal(t, model.RemoteEventFeedUpdateFinished, sink.events[1].Type)
	assert.Equal(t, "feed", sink.events[0].FeedID)
	assert.Equal(t, "feed", sink.events[1].FeedID)
}

func TestFetchEpisodesRecordsDiscoveredEvents(t *testing.T) {
	sink := &recordingEventSink{}
	manager := &Manager{
		db:              &hookDB{episodes: []*model.Episode{testEpisode()}},
		remoteEventSink: sink,
	}
	feedConfig := testFeedConfig()
	feedConfig.PageSize = 1

	episodes, err := manager.fetchEpisodes(context.Background(), feedConfig)

	require.NoError(t, err)
	require.Len(t, episodes, 1)
	require.Len(t, sink.events, 1)
	assert.Equal(t, model.RemoteEventEpisodeDiscovered, sink.events[0].Type)
	assert.Equal(t, "feed", sink.events[0].FeedID)
	assert.Equal(t, "episode", sink.events[0].LocalEpisodeID)
}

func TestDownloadEpisodesRecordsDownloadFinishedEvent(t *testing.T) {
	sink := &recordingEventSink{}
	manager := &Manager{
		downloader:      hookDownloader{body: "audio"},
		db:              &hookDB{},
		fs:              &hookFS{},
		remoteEventSink: sink,
	}

	err := manager.downloadEpisodes(context.Background(), testFeedConfig(), []*model.Episode{testEpisode()})

	require.NoError(t, err)
	require.Len(t, sink.events, 1)
	assert.Equal(t, model.RemoteEventDownloadFinished, sink.events[0].Type)
	assert.Equal(t, "episode", sink.events[0].LocalEpisodeID)
}

func TestDownloadEpisodesLogsSummaryAfterRecovery(t *testing.T) {
	var output bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: errors.New("The handshake operation timed out")},
		{body: "audio", summary: &ytdl.DownloadSummary{FormatID: "18", AudioCodec: "mp4a.40.2", Protocol: "https", ConfiguredPlayerClient: "mweb", Stage: "complete"}},
	})
	require.Equal(t, 2, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFinished, events[0].Type)
	text := output.String()
	assert.Equal(t, 1, strings.Count(text, "episode download summary"))
	assert.Contains(t, text, "attempts=2")
	assert.Contains(t, text, "download_status=success")
	assert.Contains(t, text, "format_id=18")
	assert.Contains(t, text, "audio_codec=mp4a.40.2")
	assert.Contains(t, text, "protocol=https")
	assert.Contains(t, text, "configured_player_client=mweb")
	assert.Contains(t, text, "elapsed_ms=")
}

func TestDownloadEpisodesLogsWrappedFailureSummaryAfterRetries(t *testing.T) {
	var output bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	terminal := fmt.Errorf("download: %w", &summaryTestError{
		error:   errors.New("ERROR: [download] Got error: The read operation timed out. Giving up after 1 retries"),
		summary: ytdl.DownloadSummary{FormatID: "18", AudioCodec: "mp4a.40.2", Protocol: "https", Stage: "media"},
	})
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: terminal}, {err: terminal}, {err: terminal},
	})
	require.Equal(t, 3, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
	assert.Equal(t, terminal.Error(), events[0].ErrorDetail)
	text := output.String()
	assert.Equal(t, 1, strings.Count(text, "episode download summary"))
	assert.Contains(t, text, "attempts=3")
	assert.Contains(t, text, "download_status=failed")
	assert.Contains(t, text, "last_stage=media")
	assert.Contains(t, text, "format_id=18")
	assert.Contains(t, text, "metadata_available=true")
}

func TestDownloadEpisodesRecoversFromTransientYouTube403(t *testing.T) {
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: errors.New("HTTP Error 403: Forbidden")},
		{body: "audio"},
	})

	require.Equal(t, 2, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFinished, events[0].Type)
}

func TestDownloadEpisodesRecoversFromTransientYouTubeTLSFailure(t *testing.T) {
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: errors.New("ssl.SSLEOFError: [SSL: UNEXPECTED_EOF_WHILE_READING]")},
		{body: "audio"},
	})

	require.Equal(t, 2, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFinished, events[0].Type)
}

func TestDownloadEpisodesRecoversFromYouTubeHandshakeTimeout(t *testing.T) {
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: errors.New("_ssl.c:989: The handshake operation timed out")},
		{body: "audio"},
	})

	require.Equal(t, 2, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFinished, events[0].Type)
}

func TestDownloadEpisodesUsesCapturedRetryReason(t *testing.T) {
	for _, test := range []struct {
		name, reason, message string
		cause                 error
		nonYouTube            bool
		wantCalls             int
	}{
		{name: "signal omitted from text", reason: "tls_transport", message: "ERROR: download failed", wantCalls: 2},
		{name: "no captured signal", message: "The handshake operation timed out", wantCalls: 1},
		{name: "cancellation takes precedence", reason: "tls_transport", cause: context.Canceled, wantCalls: 1},
		{name: "deadline takes precedence", reason: "http_403", cause: context.DeadlineExceeded, wantCalls: 1},
		{name: "provider takes precedence", reason: "http_403", nonYouTube: true, wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := &retryReasonTestError{error: errors.New(test.message), reason: test.reason, cause: test.cause}
			feedConfig := testFeedConfig()
			if test.nonYouTube {
				feedConfig.URL = "https://vimeo.com/12345"
			}
			downloader, events := runDownloadScenario(t, context.Background(), feedConfig, []downloadResult{
				{err: fmt.Errorf("download: %w", failure)}, {body: "audio"},
			})
			assert.Equal(t, test.wantCalls, downloader.calls)
			require.Len(t, events, 1)
			wantEvent := model.RemoteEventDownloadFailed
			if test.wantCalls == 2 {
				wantEvent = model.RemoteEventDownloadFinished
			}
			assert.Equal(t, wantEvent, events[0].Type)
		})
	}
}

func TestDownloadEpisodesRecoversFromYouTubeMediaReadTimeout(t *testing.T) {
	// yt-dlp can exhaust its media retries after downloading part of format 18.
	// This terminal transport error does not contain a TLS handshake or EOF error.
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: errors.New("[info] episode: Downloading 1 format(s): 18\n" +
			"[download] Got error: The read operation timed out. Retrying (1/1)...\n" +
			"ERROR: \r[download] Got error: The read operation timed out. Giving up after 1 retries\n")},
		{body: "audio"},
	})

	require.Equal(t, 2, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFinished, events[0].Type)
}

func TestDownloadEpisodesRecordsOneFailureAfterYouTubeRetriesAreExhausted(t *testing.T) {
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: errors.New("HTTP Error 403: Forbidden")},
		{err: errors.New("HTTP Error 403: Forbidden")},
		{err: errors.New("HTTP Error 403: Forbidden")},
	})

	require.Equal(t, 3, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
}

func TestDownloadEpisodesRetriesBilibiliNoDataBlocksOnce(t *testing.T) {
	biliFeed := &feed.Config{
		ID:     "bili-feed",
		URL:    "https://space.bilibili.com/123",
		Format: model.FormatAudio,
	}
	noDataErr := &summaryTestError{
		error:   errors.New("ERROR: Did not get any data blocks"),
		summary: ytdl.DownloadSummary{Stage: "media", NoDataBlocks: true},
	}

	t.Run("recovers on second attempt", func(t *testing.T) {
		downloader, events := runDownloadScenario(t, context.Background(), biliFeed, []downloadResult{
			{err: noDataErr},
			{body: "audio"},
		})
		require.Equal(t, 2, downloader.calls)
		require.Len(t, events, 1)
		assert.Equal(t, model.RemoteEventDownloadFinished, events[0].Type)
	})

	t.Run("stops after single retry when error persists", func(t *testing.T) {
		downloader, events := runDownloadScenario(t, context.Background(), biliFeed, []downloadResult{
			{err: noDataErr},
			{err: noDataErr},
		})
		require.Equal(t, 2, downloader.calls)
		require.Len(t, events, 1)
		assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
	})

	t.Run("does not retry non no_data_blocks error", func(t *testing.T) {
		downloader, events := runDownloadScenario(t, context.Background(), biliFeed, []downloadResult{
			{err: &summaryTestError{error: errors.New("other error"), summary: ytdl.DownloadSummary{Stage: "extract"}}},
		})
		require.Equal(t, 1, downloader.calls)
		require.Len(t, events, 1)
		assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
	})

	t.Run("aborts backoff on canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		downloader := &sequenceDownloader{results: []downloadResult{{err: noDataErr}, {body: "audio"}}}
		sink := &recordingEventSink{}
		manager, err := NewUpdater(nil, nil, "", downloader, &hookDB{}, &hookFS{},
			WithRemoteEventSink(sink),
			func(m *Manager) { m.bilibiliRetryDelay = time.Minute },
		)
		require.NoError(t, err)
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		err = manager.downloadEpisodes(ctx, biliFeed, []*model.Episode{testEpisode()})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, downloader.calls)
		require.Empty(t, sink.events)
	})
}

func TestDownloadEpisodesRecordsOneFailureAfterYouTubeReadTimeoutRetriesAreExhausted(t *testing.T) {
	wantErr := errors.New("ERROR: \r[download] Got error: The read operation timed out. Giving up after 1 retries\n")
	downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
		{err: wantErr},
		{err: wantErr},
		{err: wantErr},
	})

	require.Equal(t, 3, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
	assert.Equal(t, wantErr.Error(), events[0].ErrorDetail)
}

func TestDownloadEpisodesDoesNotRetry403ForNonYouTubeFeed(t *testing.T) {
	feedConfig := testFeedConfig()
	feedConfig.URL = "https://vimeo.com/12345"
	downloader, events := runDownloadScenario(t, context.Background(), feedConfig, []downloadResult{
		{err: errors.New("HTTP Error 403: Forbidden")},
	})

	require.Equal(t, 1, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
}

func TestDownloadEpisodesDoesNotRetryReadTimeoutForNonYouTubeFeed(t *testing.T) {
	feedConfig := testFeedConfig()
	feedConfig.URL = "https://vimeo.com/12345"
	downloader, events := runDownloadScenario(t, context.Background(), feedConfig, []downloadResult{
		{err: errors.New("ERROR: \r[download] Got error: The read operation timed out. Giving up after 1 retries\n")},
	})

	require.Equal(t, 1, downloader.calls)
	require.Len(t, events, 1)
	assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
}

func TestDownloadEpisodesDoesNotRetryNonTransientYouTubeFailure(t *testing.T) {
	for _, message := range []string{
		"Sign in to confirm you are not a bot",
		"ERROR: Requested format is not available",
		"WARNING: The read operation timed out. Retrying (1/3)...\nERROR: Requested format is not available",
	} {
		t.Run(message, func(t *testing.T) {
			downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
				{err: errors.New(message)},
			})

			require.Equal(t, 1, downloader.calls)
			require.Len(t, events, 1)
			assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
		})
	}
}

func TestDownloadEpisodesStopsYouTubeRetryWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	downloader, events := runDownloadScenario(t, ctx, testFeedConfig(), []downloadResult{
		{err: errors.New("HTTP Error 403: Forbidden")},
		{body: "audio"},
	})

	assert.Equal(t, 0, downloader.calls)
	assert.Empty(t, events)
}

func TestDownloadEpisodesDoesNotRetryCanceledOrExpiredProcess(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			failure := fmt.Errorf("WARNING: The handshake operation timed out: %w", cause)
			downloader, events := runDownloadScenario(t, context.Background(), testFeedConfig(), []downloadResult{
				{err: failure}, {body: "audio"},
			})
			assert.Equal(t, 1, downloader.calls)
			require.Len(t, events, 1)
			assert.Equal(t, model.RemoteEventDownloadFailed, events[0].Type)
			assert.Equal(t, failure.Error(), events[0].ErrorDetail)
		})
	}
}

func TestDownloadRetryKeepsLastSummaryWhenRetryWaitIsCanceled(t *testing.T) {
	var output bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failure := &summaryTestError{
		error:   errors.New("HTTP Error 403: Forbidden"),
		summary: ytdl.DownloadSummary{FormatID: "18", Protocol: "https", Stage: "media", Elapsed: time.Millisecond},
	}
	downloader := &cancelingDownloader{hookDownloader: hookDownloader{err: failure}, onDownload: cancel}
	manager, err := NewUpdater(nil, nil, "", downloader, &hookDB{}, &hookFS{})
	require.NoError(t, err)
	_, err = manager.downloadEpisodeWithRetry(ctx, testFeedConfig(), testEpisode())
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, downloader.calls)
	var summaryLine string
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.Contains(line, "episode download summary") {
			summaryLine = line
		}
	}
	assert.Contains(t, summaryLine, "failure_reason=context_canceled")
	assert.Contains(t, summaryLine, "format_id=18")
	assert.Contains(t, summaryLine, "last_stage=media")
	assert.Contains(t, summaryLine, "attempt_elapsed_ms=1")
}

func TestDownloadEpisodesRecordsDownloadFailedEvent(t *testing.T) {
	wantErr := errors.New("download Authorization: Bearer secret-token failed")
	sink := &recordingEventSink{}
	manager := &Manager{
		downloader:      hookDownloader{err: wantErr},
		db:              &hookDB{},
		fs:              &hookFS{},
		remoteEventSink: sink,
	}

	err := manager.downloadEpisodes(context.Background(), testFeedConfig(), []*model.Episode{testEpisode()})

	require.NoError(t, err)
	require.Len(t, sink.events, 1)
	assert.Equal(t, model.RemoteEventDownloadFailed, sink.events[0].Type)
	assert.Equal(t, model.RemoteEventError, sink.events[0].Level)
	assert.Equal(t, wantErr.Error(), sink.events[0].ErrorDetail)
}

func TestDownloadEpisodesDoesNotRecordFinishedForExistingMedia(t *testing.T) {
	sink := &recordingEventSink{}
	manager := &Manager{
		db:              &hookDB{},
		fs:              &hookFS{existingSize: 321},
		remoteEventSink: sink,
	}

	err := manager.downloadEpisodes(context.Background(), testFeedConfig(), []*model.Episode{testEpisode()})

	require.NoError(t, err)
	assert.Empty(t, sink.events)
}

func TestRemoteFeedMetadataFromResultMapsFields(t *testing.T) {
	reportedAt := time.Date(2026, 7, 6, 12, 5, 0, 0, time.UTC)
	result := testFeedResult()

	metadata, err := remoteFeedMetadataFromResult(testFeedConfig(), result, reportedAt)

	require.NoError(t, err)
	require.NotNil(t, metadata)
	assert.Equal(t, "feed", metadata.FeedID)
	assert.Equal(t, model.ProviderYoutube, metadata.Provider)
	assert.Equal(t, "https://www.youtube.com/channel/UCrLtQJG-ZNJeU08N0SNIJzw", metadata.SourceURL)
	assert.Equal(t, "Feed Title", metadata.Title)
	assert.Equal(t, "Feed description", metadata.Description)
	assert.Equal(t, "https://example.com/cover.jpg", metadata.ImageURL)
	assert.Equal(t, "https://example.com/feed", metadata.Link)
	assert.Equal(t, "Creator", metadata.Author)
	assert.Empty(t, metadata.Category)
	assert.Empty(t, metadata.Language)
	assert.Nil(t, metadata.Explicit)
	assert.Equal(t, result.PubDate.UTC(), metadata.LastSourceUpdateAt)
	assert.Equal(t, reportedAt, metadata.ReportedAt)
}

func TestRemoteFeedMetadataFromResultUsesCustomOverrides(t *testing.T) {
	feedConfig := testFeedConfig()
	feedConfig.Custom.Title = "Custom Title"
	feedConfig.Custom.Description = "Custom description"
	feedConfig.Custom.CoverArt = "https://example.com/custom.jpg"
	feedConfig.Custom.Link = "https://example.com/custom"
	feedConfig.Custom.Author = "Custom Creator"
	feedConfig.Custom.Category = "Technology"
	feedConfig.Custom.Language = "zh-CN"
	feedConfig.Custom.Explicit = true

	metadata, err := remoteFeedMetadataFromResult(feedConfig, testFeedResult(), time.Now())

	require.NoError(t, err)
	require.NotNil(t, metadata)
	assert.Equal(t, "Custom Title", metadata.Title)
	assert.Equal(t, "Custom description", metadata.Description)
	assert.Equal(t, "https://example.com/custom.jpg", metadata.ImageURL)
	assert.Equal(t, "https://example.com/custom", metadata.Link)
	assert.Equal(t, "Custom Creator", metadata.Author)
	assert.Equal(t, "Technology", metadata.Category)
	assert.Equal(t, "zh-CN", metadata.Language)
	require.NotNil(t, metadata.Explicit)
	assert.True(t, *metadata.Explicit)
}

func TestRemoteFeedMetadataFromResultSkipsUnsupportedProvider(t *testing.T) {
	feedConfig := testFeedConfig()
	feedConfig.URL = "https://vimeo.com/example"

	metadata, err := remoteFeedMetadataFromResult(feedConfig, testFeedResult(), time.Now())

	require.NoError(t, err)
	assert.Nil(t, metadata)
}

func TestUpdateFeedReportsRemoteFeedMetadataAfterAddFeed(t *testing.T) {
	reporter := &recordingFeedMetadataReporter{}
	database := &hookDB{}
	result := testFeedResult()
	feedConfig := testFeedConfig()
	feedConfig.URL = "https://space.bilibili.com/10835521"
	manager := &Manager{
		db:                         database,
		downloader:                 hookDownloader{},
		keys:                       map[model.Provider]feed.KeyProvider{},
		remoteFeedMetadataReporter: reporter,
		builderFactory: func(_ context.Context, provider model.Provider, key string, downloader Downloader) (builder.Builder, error) {
			assert.Equal(t, model.ProviderBilibili, provider)
			assert.Empty(t, key)
			assert.NotNil(t, downloader)
			return fakeFeedBuilder{result: result}, nil
		},
	}

	err := manager.updateFeed(context.Background(), feedConfig)

	require.NoError(t, err)
	assert.Equal(t, 1, database.addFeedCalls)
	assert.Equal(t, result, database.feed)
	require.Len(t, reporter.metadata, 1)
	assert.Equal(t, "feed", reporter.metadata[0].FeedID)
	assert.Equal(t, model.ProviderBilibili, reporter.metadata[0].Provider)
	assert.Equal(t, "https://space.bilibili.com/10835521", reporter.metadata[0].SourceURL)
}

func TestUpdateFeedDoesNotReportRemoteFeedMetadataWhenBuildFails(t *testing.T) {
	reporter := &recordingFeedMetadataReporter{}
	wantErr := errors.New("builder failed")
	manager := &Manager{
		db:                         &hookDB{},
		downloader:                 hookDownloader{},
		keys:                       map[model.Provider]feed.KeyProvider{},
		remoteFeedMetadataReporter: reporter,
		builderFactory: func(context.Context, model.Provider, string, Downloader) (builder.Builder, error) {
			return fakeFeedBuilder{err: wantErr}, nil
		},
	}
	feedConfig := testFeedConfig()
	feedConfig.URL = "https://space.bilibili.com/10835521"

	err := manager.updateFeed(context.Background(), feedConfig)

	require.ErrorIs(t, err, wantErr)
	assert.Empty(t, reporter.metadata)
}

func TestUpdateFeedDoesNotReportRemoteFeedMetadataWhenAddFeedFails(t *testing.T) {
	reporter := &recordingFeedMetadataReporter{}
	wantErr := errors.New("db failed")
	manager := &Manager{
		db:                         &hookDB{addFeedErr: wantErr},
		downloader:                 hookDownloader{},
		keys:                       map[model.Provider]feed.KeyProvider{},
		remoteFeedMetadataReporter: reporter,
		builderFactory: func(context.Context, model.Provider, string, Downloader) (builder.Builder, error) {
			return fakeFeedBuilder{result: testFeedResult()}, nil
		},
	}
	feedConfig := testFeedConfig()
	feedConfig.URL = "https://space.bilibili.com/10835521"

	err := manager.updateFeed(context.Background(), feedConfig)

	require.ErrorIs(t, err, wantErr)
	assert.Empty(t, reporter.metadata)
}

func TestUpdateFeedIgnoresRemoteFeedMetadataReporterError(t *testing.T) {
	reporter := &recordingFeedMetadataReporter{err: errors.New("remote failed")}
	manager := &Manager{
		db:                         &hookDB{},
		downloader:                 hookDownloader{},
		keys:                       map[model.Provider]feed.KeyProvider{},
		remoteFeedMetadataReporter: reporter,
		builderFactory: func(context.Context, model.Provider, string, Downloader) (builder.Builder, error) {
			return fakeFeedBuilder{result: testFeedResult()}, nil
		},
	}
	feedConfig := testFeedConfig()
	feedConfig.URL = "https://space.bilibili.com/10835521"

	err := manager.updateFeed(context.Background(), feedConfig)

	require.NoError(t, err)
	assert.Len(t, reporter.metadata, 1)
}

type recordingRemoteOutbox struct {
	tasks         []*model.RemotePublishTask
	err           error
	calls         int
	dbUpdated     func() bool
	updatedAtCall []bool
}

func (r *recordingRemoteOutbox) EnqueueRemotePublishTask(_ context.Context, task *model.RemotePublishTask) error {
	r.calls++
	if r.dbUpdated != nil {
		r.updatedAtCall = append(r.updatedAtCall, r.dbUpdated())
	}
	if r.err != nil {
		return r.err
	}
	r.tasks = append(r.tasks, task)
	return nil
}

type recordingEventSink struct {
	events []model.RemoteEventDraft
}

func (r *recordingEventSink) RecordRemoteEvent(event model.RemoteEventDraft) {
	r.events = append(r.events, event)
}

type recordingFeedMetadataReporter struct {
	metadata []*model.RemoteFeedMetadata
	err      error
}

func (r *recordingFeedMetadataReporter) UpsertFeedMetadata(_ context.Context, metadata *model.RemoteFeedMetadata) error {
	r.metadata = append(r.metadata, metadata)
	return r.err
}

type fakeFeedBuilder struct {
	result *model.Feed
	err    error
}

func (f fakeFeedBuilder) Build(context.Context, *feed.Config) (*model.Feed, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.result, nil
}

type hookDB struct {
	updated      bool
	fail         error
	episodes     []*model.Episode
	feed         *model.Feed
	addFeedErr   error
	addFeedCalls int
}

func (h *hookDB) Close() error          { return nil }
func (h *hookDB) Version() (int, error) { return 0, errors.New("not implemented") }
func (h *hookDB) AddFeed(_ context.Context, _ string, feed *model.Feed) error {
	h.addFeedCalls++
	if h.addFeedErr != nil {
		return h.addFeedErr
	}
	h.feed = feed
	return nil
}
func (h *hookDB) RecordFeedUpdateSuccess(context.Context, string, time.Time) error { return nil }
func (h *hookDB) GetFeed(context.Context, string) (*model.Feed, error) {
	return nil, errors.New("not implemented")
}
func (h *hookDB) WalkFeeds(context.Context, func(*model.Feed) error) error {
	return errors.New("not implemented")
}
func (h *hookDB) DeleteFeed(context.Context, string) error { return errors.New("not implemented") }
func (h *hookDB) GetEpisode(context.Context, string, string) (*model.Episode, error) {
	return nil, errors.New("not implemented")
}
func (h *hookDB) DeleteEpisode(string, string) error { return errors.New("not implemented") }
func (h *hookDB) WalkEpisodes(_ context.Context, _ string, cb func(*model.Episode) error) error {
	for _, episode := range h.episodes {
		if err := cb(episode); err != nil {
			return err
		}
	}
	return nil
}

func (h *hookDB) UpdateEpisode(_ string, episodeID string, cb func(*model.Episode) error) error {
	if h.fail != nil {
		return h.fail
	}
	episode := &model.Episode{ID: episodeID}
	if err := cb(episode); err != nil {
		return err
	}
	h.updated = episode.Status == model.EpisodeDownloaded
	return nil
}

type hookFS struct {
	createErrFor string
	existingSize int64
	createdPath  string
}

func (h *hookFS) Open(string) (http.File, error) { return nil, errors.New("not implemented") }
func (h *hookFS) Delete(context.Context, string) error {
	return errors.New("not implemented")
}

func (h *hookFS) Size(context.Context, string) (int64, error) {
	if h.existingSize > 0 {
		return h.existingSize, nil
	}
	return 0, os.ErrNotExist
}

func (h *hookFS) Create(_ context.Context, name string, reader io.Reader) (int64, error) {
	if name == h.createErrFor {
		return 0, errors.New("publication unavailable")
	}
	h.createdPath = name
	return io.Copy(io.Discard, reader)
}

type hookDownloader struct {
	body string
	err  error
}

func (h hookDownloader) Download(context.Context, *feed.Config, *model.Episode) (io.ReadCloser, error) {
	if h.err != nil {
		return nil, h.err
	}
	return io.NopCloser(strings.NewReader(h.body)), nil
}

func (h hookDownloader) PlaylistMetadata(context.Context, string) (ytdl.PlaylistMetadata, error) {
	return ytdl.PlaylistMetadata{}, nil
}

type downloadResult struct {
	body    string
	err     error
	summary *ytdl.DownloadSummary
}

type summaryTestReader struct {
	io.ReadCloser
	summary ytdl.DownloadSummary
}

func (r *summaryTestReader) DownloadSummary() ytdl.DownloadSummary { return r.summary }

type summaryTestError struct {
	error
	summary ytdl.DownloadSummary
}

func (e *summaryTestError) DownloadSummary() ytdl.DownloadSummary { return e.summary }

type retryReasonTestError struct {
	error
	reason string
	cause  error
}

func (e *retryReasonTestError) Unwrap() error               { return e.cause }
func (e *retryReasonTestError) DownloadRetryReason() string { return e.reason }

type sequenceDownloader struct {
	results []downloadResult
	calls   int
}

func runDownloadScenario(t *testing.T, ctx context.Context, feedConfig *feed.Config, results []downloadResult) (*sequenceDownloader, []model.RemoteEventDraft) {
	t.Helper()
	downloader := &sequenceDownloader{results: results}
	sink := &recordingEventSink{}
	manager, err := NewUpdater(nil, nil, "", downloader, &hookDB{}, &hookFS{},
		WithRemoteEventSink(sink),
		func(manager *Manager) {
			manager.downloadRetryDelays = []time.Duration{0, 0}
			manager.bilibiliRetryDelay = 0
		},
	)
	require.NoError(t, err)

	err = manager.downloadEpisodes(ctx, feedConfig, []*model.Episode{testEpisode()})
	if ctx.Err() != nil {
		require.ErrorIs(t, err, ctx.Err())
	} else {
		require.NoError(t, err)
	}
	return downloader, sink.events
}

func (d *sequenceDownloader) Download(context.Context, *feed.Config, *model.Episode) (io.ReadCloser, error) {
	result := d.results[d.calls]
	d.calls++
	if result.err != nil {
		return nil, result.err
	}
	reader := io.NopCloser(strings.NewReader(result.body))
	if result.summary != nil {
		return &summaryTestReader{ReadCloser: reader, summary: *result.summary}, nil
	}
	return reader, nil
}

func (d *sequenceDownloader) PlaylistMetadata(context.Context, string) (ytdl.PlaylistMetadata, error) {
	return ytdl.PlaylistMetadata{}, nil
}

func testFeedConfig() *feed.Config {
	return &feed.Config{
		ID:     "feed",
		URL:    "https://www.youtube.com/channel/UCrLtQJG-ZNJeU08N0SNIJzw",
		Format: model.FormatAudio,
	}
}

func testEpisode() *model.Episode {
	return &model.Episode{
		ID:          "episode",
		Title:       "Episode",
		Description: "Episode description",
		Thumbnail:   "https://example.com/episode.jpg",
		Duration:    123,
		VideoURL:    "https://www.youtube.com/watch?v=episode",
		PubDate:     time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC),
		Status:      model.EpisodeNew,
	}
}

func testFeedResult() *model.Feed {
	return &model.Feed{
		ID:          "feed",
		Title:       "Feed Title",
		Description: "Feed description",
		CoverArt:    "https://example.com/cover.jpg",
		ItemURL:     "https://example.com/feed",
		Author:      "Creator",
		PubDate:     time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC),
		Episodes:    []*model.Episode{testEpisode()},
	}
}

func TestYouTubeBotRejectionExponentialBackoffAndRecovery(t *testing.T) {
	ctx := context.Background()
	database, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	feedConfig := testFeedConfig()
	feedConfig.PageSize = 1
	ep1 := testEpisode()
	ep1.ID = "bot-ep"
	ep2 := testEpisode()
	ep2.ID = "fresh-ep"
	ep2.PubDate = ep1.PubDate.Add(-time.Minute)

	require.NoError(t, database.AddFeed(ctx, feedConfig.ID, &model.Feed{
		ID:       feedConfig.ID,
		Episodes: []*model.Episode{ep1, ep2},
	}))

	current := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	botErr := errors.New("ERROR: [youtube] bot-ep: Sign in to confirm you\u2019re not a bot.")
	sink := &recordingEventSink{}
	storage := &hookFS{}
	downloader := &sequenceDownloader{
		results: []downloadResult{
			{err: botErr},
			{err: botErr},
			{body: "recovered-audio"},
		},
	}
	manager := &Manager{
		downloader:      downloader,
		db:              database,
		fs:              storage,
		remoteEventSink: sink,
		now:             func() time.Time { return current },
	}

	// Attempt 1: bot rejection sets RetryCount=1 and 2h backoff.
	require.NoError(t, manager.downloadEpisodes(ctx, feedConfig, []*model.Episode{ep1}))
	stored, err := database.GetEpisode(ctx, feedConfig.ID, ep1.ID)
	require.NoError(t, err)
	assert.Equal(t, model.EpisodeError, stored.Status)
	assert.Equal(t, 1, stored.RetryCount)
	assert.Equal(t, "youtube_bot_rejection", stored.LastErrorCode)
	assert.Equal(t, current.Add(2*time.Hour), stored.NextRetryAt)
	require.Len(t, sink.events, 1)
	assert.Equal(t, "youtube_bot_rejection", sink.events[0].ErrorCode)

	// AddFeed must preserve backoff metadata on existing episode.
	require.NoError(t, database.AddFeed(ctx, feedConfig.ID, &model.Feed{
		ID:       feedConfig.ID,
		Episodes: []*model.Episode{ep1, ep2},
	}))

	// 1h later: bot-ep is skipped and does not consume pageSize=1, so fresh-ep is queued.
	current = current.Add(1 * time.Hour)
	queued, err := manager.fetchEpisodes(ctx, feedConfig)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	assert.Equal(t, ep2.ID, queued[0].ID)

	// At +2h: bot-ep becomes due again; second failure backs off for 4h.
	current = current.Add(1 * time.Hour)
	queued, err = manager.fetchEpisodes(ctx, feedConfig)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	assert.Equal(t, ep1.ID, queued[0].ID)

	require.NoError(t, manager.downloadEpisodes(ctx, feedConfig, queued))
	stored, err = database.GetEpisode(ctx, feedConfig.ID, ep1.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, stored.RetryCount)
	assert.Equal(t, current.Add(4*time.Hour), stored.NextRetryAt)

	// At +4h: bot-ep succeeds and clears backoff state.
	current = current.Add(4 * time.Hour)
	queued, err = manager.fetchEpisodes(ctx, feedConfig)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	assert.Equal(t, ep1.ID, queued[0].ID)

	require.NoError(t, manager.downloadEpisodes(ctx, feedConfig, queued))
	stored, err = database.GetEpisode(ctx, feedConfig.ID, ep1.ID)
	require.NoError(t, err)
	assert.Equal(t, model.EpisodeDownloaded, stored.Status)
	assert.Zero(t, stored.RetryCount)
	assert.True(t, stored.NextRetryAt.IsZero())
	assert.Empty(t, stored.LastErrorCode)
}

func TestYouTubeBotRejectionBackoffScheduleCapsAt24Hours(t *testing.T) {
	assert.Equal(t, 2*time.Hour, youtubeBotRejectionBackoff(1))
	assert.Equal(t, 4*time.Hour, youtubeBotRejectionBackoff(2))
	assert.Equal(t, 8*time.Hour, youtubeBotRejectionBackoff(3))
	assert.Equal(t, 16*time.Hour, youtubeBotRejectionBackoff(4))
	assert.Equal(t, 24*time.Hour, youtubeBotRejectionBackoff(5))
	assert.Equal(t, 24*time.Hour, youtubeBotRejectionBackoff(10))
}

func TestNonBotDownloadErrorDoesNotBackoff(t *testing.T) {
	ctx := context.Background()
	database, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	feedConfig := testFeedConfig()
	ep := testEpisode()
	require.NoError(t, database.AddFeed(ctx, feedConfig.ID, &model.Feed{
		ID:       feedConfig.ID,
		Episodes: []*model.Episode{ep},
	}))

	sink := &recordingEventSink{}
	manager := &Manager{
		downloader:      &sequenceDownloader{results: []downloadResult{{err: errors.New("network reset")}}},
		db:              database,
		fs:              &hookFS{},
		remoteEventSink: sink,
	}
	require.NoError(t, manager.downloadEpisodes(ctx, feedConfig, []*model.Episode{ep}))
	stored, err := database.GetEpisode(ctx, feedConfig.ID, ep.ID)
	require.NoError(t, err)
	assert.Equal(t, model.EpisodeError, stored.Status)
	assert.Zero(t, stored.RetryCount)
	assert.True(t, stored.NextRetryAt.IsZero())
	assert.Equal(t, "download_failed", stored.LastErrorCode)
	require.Len(t, sink.events, 1)
	assert.Equal(t, "download_failed", sink.events[0].ErrorCode)
}
