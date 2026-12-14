package daemon

import (
	"sync"
	"testing"

	"syna/internal/common/protocol"
)

func TestActivityTracksOverlappingWorkAndClears(t *testing.T) {
	d, cancel := newTestDaemon(t)
	defer cancel()
	d.mu.Lock()
	d.syncMu.Lock()
	defer d.mu.Unlock()
	defer d.syncMu.Unlock()
	endUpload := d.beginActivity("uploading")
	endUpload2 := d.beginActivity("uploading")
	endDownload := d.beginActivity("downloading")
	endScan := d.beginActivity("scanning")
	endSync := d.beginActivity("syncing")
	status, err := d.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.Activity == nil || *status.Activity != (protocol.SyncActivity{Syncing: 1, Scanning: 1, Uploading: 2, Downloading: 1}) {
		t.Fatalf("activity: %+v", status.Activity)
	}
	endUpload()
	if got := d.currentActivity(); got.Uploading != 1 {
		t.Fatalf("lost overlapping upload: %+v", got)
	}
	endDownload()
	endUpload2()
	endScan()
	endSync()
	if got := d.currentActivity(); got != (protocol.SyncActivity{}) {
		t.Fatalf("activity did not clear: %+v", got)
	}
}

func TestActivityConcurrentReaders(t *testing.T) {
	d := &Daemon{}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 100 {
				done := d.beginActivity("uploading")
				_ = d.currentActivity()
				done()
			}
		})
	}
	wg.Wait()
	if got := d.currentActivity(); got != (protocol.SyncActivity{}) {
		t.Fatalf("activity: %+v", got)
	}
}
