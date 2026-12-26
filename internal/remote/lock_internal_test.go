package remote

import (
	"bufio"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

// The host drops a lock whose holder falls silent, so the holder must keep sending lines
// until Release, which closes stdin.
func TestLock_Beat(t *testing.T) {
	if lockExpiry < 4*keepAliveInterval {
		t.Fatalf("a lock expires after %s, too soon for a line every %s", lockExpiry, keepAliveInterval)
	}
	synctest.Test(t, func(t *testing.T) {
		pr, pw := io.Pipe()
		l := &Lock{stdin: pw, released: make(chan struct{})}
		go l.beat()

		stdin := bufio.NewReader(pr)
		for range 3 {
			start := time.Now()
			if line, err := stdin.ReadString('\n'); err != nil || line != "\n" {
				t.Fatalf("read %q, %v", line, err)
			}
			if d := time.Since(start); d != keepAliveInterval {
				t.Fatalf("a line after %s, want %s", d, keepAliveInterval)
			}
		}
		close(l.released)
		if _, err := stdin.ReadString('\n'); err != io.EOF {
			t.Fatalf("after Release: %v, want stdin closed", err)
		}
	})
}
