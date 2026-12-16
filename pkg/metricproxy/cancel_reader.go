package metricproxy

import (
	"context"
	"io"
	"sync"
)

// cancelReadCloser wraps an io.ReadCloser so that it is closed as soon as ctx
// is done, unblocking any pending Read. Reads after cancellation return the
// context's error. It replaces moby's ioutils.NewCancelReadCloser, which
// pulled the entire moby module (and its advisories) in for one helper.
type cancelReadCloser struct {
	ctx       context.Context //nolint:containedctx
	rc        io.ReadCloser
	stop      func() bool
	closeOnce sync.Once
	closeErr  error
}

func newCancelReadCloser(ctx context.Context, rc io.ReadCloser) *cancelReadCloser {
	crc := &cancelReadCloser{ctx: ctx, rc: rc}
	crc.stop = context.AfterFunc(ctx, func() { _ = crc.closeUnderlying() })
	return crc
}

func (c *cancelReadCloser) closeUnderlying() error {
	c.closeOnce.Do(func() { c.closeErr = c.rc.Close() })
	return c.closeErr
}

// Read reads from the underlying reader, or returns the context error if the
// context has been cancelled.
func (c *cancelReadCloser) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err //nolint:wrapcheck
	}
	n, err := c.rc.Read(p)
	if err != nil {
		if cerr := c.ctx.Err(); cerr != nil {
			return n, cerr //nolint:wrapcheck
		}
	}
	return n, err //nolint:wrapcheck
}

// Close stops watching the context and closes the underlying reader.
func (c *cancelReadCloser) Close() error {
	c.stop()
	return c.closeUnderlying()
}
