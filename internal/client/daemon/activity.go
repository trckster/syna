package daemon

import "syna/internal/common/protocol"

// Activity uses a separate lock so status stays readable during syncMu/mu-held
// transfers. Counters preserve overlapping and nested operations.
func (d *Daemon) beginActivity(kind string) func() {
	d.activityMu.Lock()
	var counter *int
	switch kind {
	case "scanning":
		counter = &d.activity.Scanning
	case "uploading":
		counter = &d.activity.Uploading
	case "downloading":
		counter = &d.activity.Downloading
	default:
		counter = &d.activity.Syncing
	}
	*counter++
	d.activityMu.Unlock()
	return func() {
		d.activityMu.Lock()
		*counter--
		d.activityMu.Unlock()
	}
}

func (d *Daemon) currentActivity() protocol.SyncActivity {
	d.activityMu.Lock()
	defer d.activityMu.Unlock()
	return d.activity
}
