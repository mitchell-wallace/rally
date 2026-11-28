package codex

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A codex --json event line longer than bufio's default 64 KB token cap must
// not stop the live stream reader. Before the fix the reader goroutine hit
// bufio.ErrTooLong and stopped draining stdout; codex then blocked on a full
// pipe until rally's stall threshold killed the try (pray-6026 try 3,
// pray-927a; beaver 01M8GTMMCR).
func TestRunCodexCommand_LongEventLine(t *testing.T) {
	// 200 KB line, then enough further output to overflow a 64 KB pipe buffer
	// if nobody is reading, then a marker line.
	script := `head -c 204800 /dev/zero | tr '\0' 'a'; echo; ` +
		`i=0; while [ $i -lt 2000 ]; do echo "{\"type\":\"filler\",\"n\":$i,\"pad\":\"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\"}"; i=$((i+1)); done; ` +
		`echo '{"type":"thread.started","thread_id":"tid-after-long-line"}'`
	cmd := exec.Command("sh", "-c", script)

	var session string
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := runCodexCommand(cmd, "", nil, func(s string) { session = s })
		done <- result{out, err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("runCodexCommand error: %v", r.err)
		}
		if !bytes.Contains(r.out, []byte(strings.Repeat("a", 204800))) {
			t.Fatalf("long line missing from captured output (len %d)", len(r.out))
		}
		if session != "tid-after-long-line" {
			t.Fatalf("event after the long line not seen: session=%q", session)
		}
	case <-time.After(20 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		t.Fatal("runCodexCommand hung: stream reader stopped draining stdout after a long line")
	}
}
