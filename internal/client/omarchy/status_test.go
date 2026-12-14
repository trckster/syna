package omarchy

import (
	"os/exec"
	"testing"
)

func TestPanelStatesAndUntrustedText(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required to test the QML JavaScript state model")
	}
	script, err := assets.ReadFile("plugin/Status.js")
	if err != nil {
		t.Fatal(err)
	}
	checks := `
const assert = require('node:assert/strict');
const live = {connection_state: 'live', activity: {}};
for (const [status, expected] of [
 [null, 'unavailable'],
 [{connection_state:'daemon_unavailable'}, 'unavailable'],
 [{...live, activity:{uploading:1}}, 'uploading'],
 [{...live, activity:{downloading:1}}, 'downloading'],
 [{...live, activity:{uploading:1, downloading:1}}, 'transferring'],
 [{...live, activity:{syncing:1, scanning:1}}, 'scanning'],
 [{...live, activity:{syncing:1}}, 'syncing'],
 [live, 'ready'],
 [{connection_state:'live'}, 'legacy'],
 [{connection_state:'new_state'}, 'unknown'],
 [{...live, pending_ops:2}, 'pending'],
 [{...live, warnings:['ignored symlink']}, 'warning'],
 [{...live, issues:[{kind:'watcher'}]}, 'warning'],
 [{...live, last_error:'bad data', activity:{uploading:1}}, 'error'],
 [{...live, connection_state:'degraded'}, 'error'],
 [{...live, connection_state:'blocked_nonempty'}, 'blocked'],
 [{...live, connection_state:'workspace_purged'}, 'purged'],
 [{...live, connection_state:'authenticating'}, 'connecting'],
 [{...live, connection_state:'catching_up'}, 'restoring'],
 [{...live, connection_state:'needs_bootstrap'}, 'restoring'],
 [{...live, connection_state:'disconnected'}, 'disconnected'],
]) {
 assert.equal(phase(status), expected);
 assert.ok(icon(expected));
}
const markup = '<img src="https://example.invalid/tracker"> & <b>file</b>';
assert.equal(details({last_error:markup, warnings:[markup]}), markup+'\n'+markup);
assert.equal(roots({tracked_roots:[{home_rel_path:markup, state:'active'}, {state:'removed'}]})[0].home_rel_path, markup);
assert.equal(roots({tracked_roots: Array(100).fill({state:'active'})}).length, 50);
assert.equal(details({warnings:Array(100).fill('x'.repeat(10000))}).length, 10*2048+9);
`
	cmd := exec.Command(node, "-e", string(script)+checks)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("panel state model: %v\n%s", err, output)
	}
}
