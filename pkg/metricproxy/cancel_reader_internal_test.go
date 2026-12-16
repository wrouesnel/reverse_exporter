package metricproxy

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type trackingCloser struct {
	io.Reader
	closed int
}

func (t *trackingCloser) Close() error {
	t.closed++
	return nil
}

func TestCancelReadCloserReadsAndCloses(t *testing.T) {
	t.Parallel()
	tc := &trackingCloser{Reader: strings.NewReader("hello")}
	crc := newCancelReadCloser(context.Background(), tc)
	b, err := io.ReadAll(crc)
	if err != nil || string(b) != "hello" {
		t.Fatalf("unexpected read: %q %v", b, err)
	}
	if err := crc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := crc.Close(); err != nil {
		t.Fatal(err)
	}
	if tc.closed != 1 {
		t.Fatalf("expected exactly one close, got %d", tc.closed)
	}
}

func TestCancelReadCloserCancel(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	defer pw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	crc := newCancelReadCloser(ctx, pr)
	done := make(chan error, 1)
	go func() {
		_, err := crc.Read(make([]byte, 10))
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if err := crc.Close(); err != nil {
		t.Fatal(err)
	}
}
