package spotify

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/2beens/serjtubincom/internal/telemetry/tracing"

	log "github.com/sirupsen/logrus"
	"github.com/zmb3/spotify/v2"
)

//go:generate mockgen -source=$GOFILE -destination=tracker_mocks_test.go -package=spotify_test

type tracksRepo interface {
	GetLastPlayedTrackTime(context.Context) (time.Time, error)
	Add(context.Context, TrackDBRecord) error
}

type spotifyClient interface {
	PlayerRecentlyPlayedOpt(ctx context.Context, opt *spotify.RecentlyPlayedOptions) ([]spotify.RecentlyPlayedItem, error)
}

const (
	statusUninitialized = "uninitialized"
	statusRunning       = "running"
	statusStopped       = "stopped"
)

// ErrSpotifyClientNotInitialized is returned when the tracker is used before
// the Spotify OAuth callback has attached a client. A process restart clears that client.
var ErrSpotifyClientNotInitialized = errors.New("spotify client is not initialized")

// Tracker fires at every interval, fetches the logged-in user's recently played
// tracks and saves them to the database.
type Tracker struct {
	mu sync.Mutex

	repo                 tracksRepo
	client               spotifyClient
	running              bool
	stopping             bool
	cancel               context.CancelFunc
	fireInterval         time.Duration
	periodicCheckEnabled bool
	wg                   sync.WaitGroup
}

func NewTracker(
	repo tracksRepo,
	fireInterval time.Duration,
) *Tracker {
	return &Tracker{
		repo:                 repo,
		fireInterval:         fireInterval,
		periodicCheckEnabled: true,
	}
}

func (t *Tracker) WithSpotifyClient(client spotifyClient) *Tracker {
	t.mu.Lock()
	t.client = client
	t.mu.Unlock()
	return t
}

func (t *Tracker) IsRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.running
}

func (t *Tracker) hasClient() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.client != nil
}

func (t *Tracker) Status() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == nil {
		return statusUninitialized
	}
	if t.running {
		return statusRunning
	}
	return statusStopped
}

func (t *Tracker) Stop() {
	t.mu.Lock()
	if !t.running {
		t.mu.Unlock()
		return
	}
	t.stopping = true
	cancel := t.cancel
	t.mu.Unlock()

	cancel()
	t.wg.Wait()

	t.mu.Lock()
	t.running = false
	t.stopping = false
	t.cancel = nil
	t.mu.Unlock()
	log.Debugf("tracker stopped")
}

func (t *Tracker) EnablePeriodicCheck() {
	t.mu.Lock()
	t.periodicCheckEnabled = true
	t.mu.Unlock()
	log.Debugln("periodic check enabled")
}

func (t *Tracker) DisablePeriodicCheck() {
	t.mu.Lock()
	t.periodicCheckEnabled = false
	t.mu.Unlock()
	log.Debugln("periodic check disabled")
}

// PeriodicStatusCheck is a function that will check its own state periodically,
// and log an error in case the tracker is not running or its spotify client is nil.
// Why? Because error log will be report to sentry, and sentry will send me an email, that's why.
func (t *Tracker) PeriodicStatusCheck() {
	// we can use fireInterval as the interval for the status check as well, why not
	for {
		time.Sleep(t.fireInterval)
		t.mu.Lock()
		periodic := t.periodicCheckEnabled
		running := t.running
		hasClient := t.client != nil
		t.mu.Unlock()
		// I still want to be able to suppress this if it starts annoying me while on vacation
		if !periodic {
			continue
		}
		if !running {
			log.Errorf("[spotify tracker] not running")
		}
		if !hasClient {
			log.Errorf("[spotify tracker] spotify client is nil")
		}
	}
}

// Start starts the tracker loop. The first fetch runs inside the loop, so a missing
// client or a failed fetch cannot leave the tracker marked running with no goroutine.
func (t *Tracker) Start() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.client == nil {
		return ErrSpotifyClientNotInitialized
	}
	if t.running || t.stopping {
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	t.running = true
	t.wg.Go(func() { t.loop(ctx) })
	log.Debugf("starting tracker loop, next fire in: %s", t.fireInterval)
	return nil
}

func (t *Tracker) loop(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("[spotify tracker] loop panicked: %v\n%s", recovered, debug.Stack())
			t.mu.Lock()
			// Stop owns the flag while it waits. Clearing it here would let Start
			// launch a second loop that Stop's Wait would then block on forever.
			if t.stopping {
				t.mu.Unlock()
				return
			}
			t.running = false
			cancel := t.cancel
			t.cancel = nil
			t.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
	}()

	t.saveOnce(ctx)

	ticker := time.NewTicker(t.fireInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			log.Debugf("tracker tick, saving recently played tracks ...")
			t.saveOnce(ctx)
		}
	}
}

func (t *Tracker) saveOnce(ctx context.Context) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "spotify.tracker.tick")
	err := t.SaveRecentlyPlayedTracks(ctx)
	if err != nil {
		log.Errorf("failed to save (some) recently played tracks: %s", err)
	}
	tracing.EndSpanWithErrCheck(span, err)
}

func (t *Tracker) spotifyClient() (spotifyClient, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == nil {
		return nil, ErrSpotifyClientNotInitialized
	}
	return t.client, nil
}

func (t *Tracker) SaveRecentlyPlayedTracks(ctx context.Context) (err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "spotify.tracker.saveRecentlyPlayedTracks")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()

	client, err := t.spotifyClient()
	if err != nil {
		return err
	}

	lastPlayedTrackTime, err := t.repo.GetLastPlayedTrackTime(ctx)
	if err != nil {
		return fmt.Errorf("get last played track time: %w", err)
	}
	log.Debugf("last played track time: %s", lastPlayedTrackTime)

	// check if the last played track time is zero, if so, set it to 7 days ago
	if lastPlayedTrackTime.IsZero() {
		lastPlayedTrackTime = time.Now().Add(-7 * 24 * time.Hour)
	}

	// also add a few seconds to the last played track time to avoid fetching the same track again
	lastPlayedTrackTime = lastPlayedTrackTime.Add(5 * time.Second)

	ops := spotify.RecentlyPlayedOptions{
		// AfterEpochMs is a Unix epoch in milliseconds that describes a time after
		// which to return songs.
		AfterEpochMs: lastPlayedTrackTime.Unix() * 1000,
		Limit:        35,
	}

	tracks, err := client.PlayerRecentlyPlayedOpt(ctx, &ops)
	if err != nil {
		return fmt.Errorf("get recently played tracks: %w", err)
	}
	log.Debugf("got %d recently played tracks", len(tracks))

	for _, track := range tracks {
		trackDBRecord := NewTrackDBRecordFromRecentlyPlayedItem(track)
		if addErr := t.repo.Add(ctx, trackDBRecord); addErr != nil {
			err = errors.Join(err, fmt.Errorf(
				"add track [spid:%s song:%s-%s] to db: %w",
				trackDBRecord.SpotifyID, trackDBRecord.Artists, trackDBRecord.Name, addErr,
			))
		} else {
			log.Debugf("saved track -> %s: %s [at: %s]", trackDBRecord.Artists, trackDBRecord.Name, trackDBRecord.PlayedAt)
		}
	}

	if err != nil {
		return fmt.Errorf("save recently played tracks: %w", err)
	}

	return nil
}
