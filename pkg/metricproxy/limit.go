package metricproxy

import (
	"errors"
	"fmt"
	"io"
)

// ErrResponseTooLarge is returned when a backend's output exceeds its exporter's
// max_response_bytes.
var ErrResponseTooLarge = errors.New("response exceeds max_response_bytes")

// limitedReader returns ErrResponseTooLarge once more than limit bytes have been
// read. A limit of 0 means unlimited.
type limitedReader struct {
	reader    io.Reader
	limit     int64
	remaining int64
}

func limitReader(reader io.Reader, limit int64) io.Reader {
	if limit <= 0 {
		return reader
	}
	return &limitedReader{reader: reader, limit: limit, remaining: limit}
}

func (lr *limitedReader) Read(buf []byte) (int, error) {
	if lr.remaining < 0 {
		return 0, fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, lr.limit)
	}
	// Read one byte past the limit, to tell "exactly the limit" from "over it".
	if int64(len(buf)) > lr.remaining+1 {
		buf = buf[:lr.remaining+1]
	}
	n, err := lr.reader.Read(buf)
	lr.remaining -= int64(n)
	if lr.remaining < 0 {
		return n + int(lr.remaining), fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, lr.limit)
	}
	return n, err //nolint:wrapcheck // passes through the underlying reader's io.EOF
}

// limitedWriter accepts at most limit bytes. The write which would exceed it fails
// with ErrResponseTooLarge and calls onExceeded, so the writer's source can be
// stopped. A limit of 0 means unlimited.
type limitedWriter struct {
	writer     io.Writer
	remaining  int64
	onExceeded func(error)
}

func limitWriter(writer io.Writer, limit int64, onExceeded func(error)) io.Writer {
	if limit <= 0 {
		return writer
	}
	return &limitedWriter{writer: writer, remaining: limit, onExceeded: onExceeded}
}

func (lw *limitedWriter) Write(buf []byte) (int, error) {
	if int64(len(buf)) > lw.remaining {
		lw.remaining = 0
		err := fmt.Errorf("%w (output over the limit)", ErrResponseTooLarge)
		lw.onExceeded(err)
		return 0, err
	}
	lw.remaining -= int64(len(buf))
	return lw.writer.Write(buf) //nolint:wrapcheck
}
