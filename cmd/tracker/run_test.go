package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A tracker that starts empty after a failed restore would replicate that over
// the backup and let publisher names be claimed again.
func TestRunScriptStopsWhenRestoreFails(t *testing.T) {
	if _, err := os.Stat("/data/weightless.db"); err == nil {
		t.Skip("/data/weightless.db exists, so the script would not restore")
	}
	for status, wantStarted := range map[string]bool{"0": true, "1": false} {
		bin := t.TempDir()
		for name, script := range map[string]string{
			"litestream": "#!/bin/sh\n[ \"$1\" = restore ] && exit " + status + "\nexit 0\n",
			"weightless": "#!/bin/sh\necho TRACKER-STARTED\n",
		} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("sh", "../../scripts/run.sh")
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if started := strings.Contains(string(out), "TRACKER-STARTED"); started != wantStarted || (err == nil) != wantStarted {
			t.Errorf("restore exit %s: started %v, err %v\n%s", status, started, err, out)
		}
	}
}
