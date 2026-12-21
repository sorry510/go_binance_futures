//go:build darwin && cgo

package historicalmarket

/*
#cgo LDFLAGS: -lcompression
#include <compression.h>
#include <stdlib.h>

// Keep Go buffers borrowed only for this call, never between reads.
static int inflateChunk(compression_stream *s, const uint8_t *src, size_t n,
                        uint8_t *dst, size_t cap, int final) {
    s->src_ptr = src;
    s->src_size = n;
    s->dst_ptr = dst;
    s->dst_size = cap;
    int rc = compression_stream_process(s, final ? COMPRESSION_STREAM_FINALIZE : 0);
    s->src_ptr = NULL;
    s->dst_ptr = NULL;
    return rc;
}
*/
import "C"

import (
	"io"
	"unsafe"
)

// Apple Compression's ZLIB codec accepts raw RFC 1951 DEFLATE. archive/zip
// retains responsibility for CRC and uncompressed size verification.
type indexInflater struct {
	stream  *C.compression_stream
	src     io.Reader
	buf     []byte
	pending []byte
	err     error
	done    bool
}

func newIndexInflater(src io.Reader) io.ReadCloser {
	// Compression advances src_ptr and dst_ptr up to one-past-end.
	// A concurrent Go GC must never scan those transient C cursors.
	stream := (*C.compression_stream)(C.calloc(1, C.sizeof_compression_stream))
	if stream == nil {
		return defaultInflater(src)
	}
	if C.compression_stream_init(stream, C.COMPRESSION_STREAM_DECODE, C.COMPRESSION_ZLIB) != C.COMPRESSION_STATUS_OK {
		C.free(unsafe.Pointer(stream))
		return defaultInflater(src)
	}
	return &indexInflater{stream: stream, src: src, buf: make([]byte, 128<<10)}
}

func (r *indexInflater) Close() error {
	if r.stream != nil {
		C.compression_stream_destroy(r.stream)
		C.free(unsafe.Pointer(r.stream))
		r.stream = nil
	}
	return nil
}

func (r *indexInflater) Read(out []byte) (int, error) {
	if len(out) == 0 {
		return 0, nil
	}
	if r.done {
		return 0, io.EOF
	}
	for {
		if len(r.pending) == 0 && r.err == nil {
			n, e := r.src.Read(r.buf)
			r.pending, r.err = r.buf[:n], e
		}
		final := C.int(0)
		if r.err == io.EOF {
			final = 1
		} else if r.err != nil {
			return 0, r.err
		}
		n := len(r.pending)
		rc := C.inflateChunk(r.stream, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(r.pending))), C.size_t(n), (*C.uint8_t)(unsafe.Pointer(&out[0])), C.size_t(len(out)), final)
		used := n - int(r.stream.src_size)
		wrote := len(out) - int(r.stream.dst_size)
		if rc == C.COMPRESSION_STATUS_ERROR {
			return 0, io.ErrUnexpectedEOF
		}
		r.pending = r.pending[used:]
		if rc == C.COMPRESSION_STATUS_END {
			r.done = true
			return wrote, io.EOF
		}
		if wrote > 0 {
			return wrote, nil
		}
		if used == 0 {
			return 0, io.ErrUnexpectedEOF
		}
	}
}
