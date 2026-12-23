package podcairn

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestSharedUserThreadsHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_THREADS") != "1" {
		return
	}
	for range 200 {
		go func() {
			runtime.LockOSThread()
			for {
				_ = syscall.Nanosleep(&syscall.Timespec{Sec: 60}, nil)
			}
		}()
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// Other services on the host may run many threads under the same user ID.
func TestConfinedDecoderSharedUserID(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestSharedUserThreadsHelper$")
	cmd.Env = append(os.Environ(), "PODCAIRN_TEST_THREADS=1")
	stdin, e := cmd.StdinPipe()
	catMust(t, e)
	catMust(t, cmd.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	tasks := filepath.Join("/proc", fmt.Sprint(cmd.Process.Pid), "task")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if entries, e := os.ReadDir(tasks); e == nil && len(entries) > 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("other threads did not start")
		}
	}
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	work := t.TempDir()
	catMust(t, os.WriteFile(filepath.Join(work, "episode.mp3"), raw, 0600))
	root, e := os.Open(work)
	catMust(t, e)
	defer root.Close()
	input, e := inspectIntentFile(root, "episode.mp3")
	catMust(t, e)
	defer input.close()
	result, e := validateDecoderFile(t.Context(), input)
	catMust(t, e)
	if result != decoderQualified {
		t.Fatal("decoder depends on other threads of the user", result)
	}
}
