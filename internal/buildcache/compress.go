package buildcache

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// A compressed entry is one file: gzMagic, the uncompressed size as a big-endian uint64, then a gzip stream. A
// file without the magic is the entry itself, which is how every entry was stored before compression. An entry
// whose own bytes start with the magic is always stored compressed, so the two can not be confused.
const (
	gzMagic     = "SILOGZ1\x00"
	gzHeaderLen = 16
	// gzipID starts every gzip stream (RFC 1952: ID1, ID2, deflate).
	gzipID = "\x1f\x8b\x08"
	// gzTrailerLen is the end of a gzip stream: CRC-32, then the uncompressed size modulo 2^32.
	gzTrailerLen = 8
	// gzipMinBytes is the smallest entry worth compressing, on disk and on the wire.
	gzipMinBytes = 1024
	// sampleLen is how much of an entry is held in memory to find out whether it compresses. Most Gradle,
	// Turborepo and sccache entries are compressed archives already: those are written as they are, once.
	sampleLen = 64 << 10
)

var errCorrupt = errors.New("corrupt compressed entry")

// A gzip.Writer holds about a megabyte of tables, too much to allocate for every small PUT.
var gzWriters = sync.Pool{New: func() any {
	zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed) // errs only on a bad level
	return zw
}}

func gzipTo(w io.Writer, r io.Reader) (int64, error) {
	zw := gzWriters.Get().(*gzip.Writer)
	defer gzWriters.Put(zw)
	zw.Reset(w)
	n, err := io.Copy(zw, r)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	return n, err
}

func gzHeader(size int64) []byte {
	return binary.BigEndian.AppendUint64([]byte(gzMagic), uint64(size))
}

// writeEntry writes the entry (head, then rest) to f, compressed when the head compresses. It returns the
// uncompressed length, and whether f must be rewritten plain because the whole turned out not to shrink.
func writeEntry(f *os.File, head []byte, rest io.Reader) (n int64, unshrunk bool, err error) {
	escape := bytes.HasPrefix(head, []byte(gzMagic))
	body := io.MultiReader(bytes.NewReader(head), rest)
	if !escape {
		if len(head) < gzipMinBytes {
			n, err = io.Copy(f, body)
			return n, false, err
		}
		var sample bytes.Buffer
		if _, err := gzipTo(&sample, bytes.NewReader(head)); err != nil {
			return 0, false, err
		}
		if gzHeaderLen+sample.Len() >= len(head) {
			n, err = io.Copy(f, body)
			return n, false, err
		}
	}
	bw := bufio.NewWriterSize(f, 64<<10) // gzip writes a few hundred bytes at a time
	if _, err := bw.Write(gzHeader(0)); err != nil {
		return 0, false, err
	}
	if n, err = gzipTo(bw, body); err != nil {
		return n, false, err
	}
	if err := bw.Flush(); err != nil {
		return n, false, err
	}
	if _, err := f.WriteAt(gzHeader(n), 0); err != nil { // the size is known only now
		return n, false, err
	}
	fi, err := f.Stat()
	if err != nil {
		return n, false, err
	}
	return n, !escape && fi.Size() >= n, nil
}

// Blob is an open entry.
type Blob struct {
	Size   int64 // uncompressed
	f      *os.File
	stored int64 // bytes on disk
	gz     bool
}

func (b *Blob) Close() error { return b.f.Close() }

// Gzip returns the entry's stored gzip stream and its length; ok is false when it is stored plain.
func (b *Blob) Gzip() (r io.Reader, n int64, ok bool) {
	if !b.gz {
		return nil, 0, false
	}
	return b.f, b.stored - gzHeaderLen, true
}

// Reader returns the uncompressed entry. Closing it closes the Blob.
func (b *Blob) Reader() (io.ReadCloser, error) {
	if !b.gz {
		return b.f, nil // the file itself, so that a copy to a socket can use sendfile
	}
	zr, err := gzip.NewReader(b.f)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{zr, b.f}, nil
}

// openBlob opens a stored entry. A header that does not fit its gzip stream is an error, so a damaged or cut
// off file is a miss and the next PUT replaces it.
func openBlob(path string) (*Blob, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	b, err := newBlob(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return b, nil
}

func newBlob(f *os.File) (*Blob, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	b := &Blob{Size: fi.Size(), stored: fi.Size(), f: f}
	var h [gzHeaderLen + len(gzipID)]byte
	n, err := f.ReadAt(h[:], 0)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if !bytes.HasPrefix(h[:n], []byte(gzMagic)) {
		return b, nil
	}
	if b.stored < gzHeaderLen+gzTrailerLen {
		return nil, errCorrupt
	}
	size := binary.BigEndian.Uint64(h[len(gzMagic):gzHeaderLen])
	var tail [4]byte
	if _, err := f.ReadAt(tail[:], b.stored-int64(len(tail))); err != nil {
		return nil, err
	}
	if string(h[gzHeaderLen:]) != gzipID || size > 1<<62 || binary.LittleEndian.Uint32(tail[:]) != uint32(size) {
		return nil, errCorrupt
	}
	if _, err := f.Seek(gzHeaderLen, io.SeekStart); err != nil {
		return nil, err
	}
	b.Size, b.gz = int64(size), true
	return b, nil
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			continue
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(params), "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return err == nil && q > 0
		}
		return true
	}
	return false
}

// sendBlob answers with the entry: the stored gzip stream as it is when the client takes gzip, else the
// uncompressed bytes. Both have a Content-Length, so a client notices a body that was cut off.
func sendBlob(w http.ResponseWriter, r *http.Request, b *Blob, contentType string) {
	var body io.Reader
	n := b.Size
	h := w.Header()
	if gz, gn, ok := b.Gzip(); ok && acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		body, n = gz, gn
	} else {
		rd, err := b.Reader()
		if err != nil {
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		body = rd
	}
	h.Set("Vary", "Accept-Encoding")
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.FormatInt(n, 10))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, body)
}
