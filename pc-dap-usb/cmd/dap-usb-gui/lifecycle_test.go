package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func isShutdown(a *guiApp, within time.Duration) bool {
	select {
	case <-a.shutdownCh:
		return true
	case <-time.After(within):
		return false
	}
}

func TestWindowCloseEndsBackendOnlyWithoutOpenPage(t *testing.T) {
	store, err := NewProfileStore(filepath.Join(t.TempDir(), "profiles.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	app := &guiApp{
		token:      newRandomToken(),
		store:      store,
		runner:     NewBridgeRunner(""),
		shutdownCh: make(chan struct{}),
		closeGrace: 50 * time.Millisecond,
	}
	srv := httptest.NewUnstartedServer(nil)
	app.hostAddr = srv.Listener.Addr().String()
	srv.Config.Handler = app.handler()
	srv.Start()
	defer srv.Close()

	notifyClosed := func() {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/window-closed", nil)
		req.Header.Set(sessionHeaderName, app.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("window-closed: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("window-closed status %d", resp.StatusCode)
		}
	}

	ctx, closePage := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	req.Header.Set(sessionHeaderName, app.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("events: %v", err)
	}
	defer resp.Body.Close()
	if _, err := resp.Body.Read(make([]byte, 16)); err != nil {
		t.Fatalf("events read: %v", err)
	}

	// A page is still connected (reload or second window).
	notifyClosed()
	if isShutdown(app, 300*time.Millisecond) {
		t.Fatal("shut down while a page was still connected")
	}

	closePage()
	notifyClosed()
	if !isShutdown(app, 2*time.Second) {
		t.Fatal("backend stayed alive after the last page closed")
	}
}

func TestWindowCloseWaitsForFlashJob(t *testing.T) {
	flash := &FlashService{}
	_, release, err := flash.acquireJob(context.Background(), 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	app := &guiApp{flash: flash, shutdownCh: make(chan struct{}), closeGrace: 20 * time.Millisecond}
	go app.exitWhenWindowGone()
	if isShutdown(app, 200*time.Millisecond) {
		t.Fatal("shut down in the middle of a flash job")
	}
	release()
	if !isShutdown(app, 2*time.Second) {
		t.Fatal("backend stayed alive after the flash job finished")
	}
}
