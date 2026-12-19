//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package trcli

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestEvaluatePackFileFIFO(t *testing.T) {
	current, _ := writePreviewFixture(t)
	public, _ := trustKey(t)
	key := "signer=" + hex.EncodeToString(public)
	for _, tc := range []struct {
		name   string
		prefix []string
	}{
		{"manifest", []string{"--manifest"}},
		{"previous-manifest", []string{"--manifest", current, "--previous-manifest"}},
		{"trusted-key", []string{"--trusted-key", key, "--manifest"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := unix.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			assertPackFIFORejected(t, path, append(tc.prefix, path))
		})
	}
}

func assertPackFIFORejected(t *testing.T, path string, args []string) {
	t.Helper()
	cmd := evaluatePackCmd()
	in := new(unexpectedPackInput)
	var out, stderr bytes.Buffer
	cmd.SetIn(in)
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	var err error
	select {
	case err = <-done:
	case <-time.After(time.Second):
		cleanupErr := releasePackFIFOReader(path, done)
		t.Fatalf("pack evaluation blocked on a FIFO with no peer (result after unblocking: %v)", cleanupErr)
	}

	const want = "pack preview: invalid input or evaluation failed"
	if err == nil || err.Error() != want {
		t.Fatalf("expected generic rejection, got %v", err)
	}
	if in.read || out.Len() != 0 {
		t.Fatalf("FIFO rejection read stdin or wrote stdout: read=%t stdout=%q", in.read, out.String())
	}
	if got := stderr.String(); got != "" && got != "Error: "+want+"\n" {
		t.Fatalf("unexpected stderr: %q", got)
	}
}

func releasePackFIFOReader(path string, done <-chan error) error {
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-deadline.C:
			return errors.New("command did not exit during FIFO cleanup")
		case <-retry.C:
		}
		fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENXIO) || errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		// Closing the writer without sending data lets the blocked reader see EOF.
		if err := unix.Close(fd); err != nil {
			return err
		}
	}
}

func TestEvaluatePackFileDetectorFIFO(t *testing.T) {
	path, _ := writePreviewFixture(t)
	detector := filepath.Join(filepath.Dir(path), "detector.json")
	if err := os.Remove(detector); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(detector, 0o600); err != nil {
		t.Fatal(err)
	}
	assertPackFIFORejected(t, detector, []string{"--manifest", path})
	public, private := trustKey(t)
	signTrustFixture(t, path, "signer", private)
	key := "signer=" + hex.EncodeToString(public)
	assertPackFIFORejected(t, detector, []string{"--manifest", path, "--trusted-key", key})
}
