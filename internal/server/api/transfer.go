package api

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

// transferIdle is how long an artifact upload or download may move no bytes
// before the server drops it. While bytes move, the handler keeps pushing the
// connection deadlines forward, so the server-wide read and write timeouts
// (sized for ordinary requests) never cut a large artifact in flight.
const transferIdle = 2 * time.Minute

// uploadDiskReserve is kept free on every disk an upload lands on.
const uploadDiskReserve = int64(1 << 30)

// measureDisk returns the device a directory lives on and its free bytes.
var measureDisk = diskOf

// transferDeadlines pushes a connection's read and/or write deadline forward
// as an artifact moves. Errors are ignored: where the connection does not
// support per-request deadlines the server-wide timeouts stay in force.
type transferDeadlines struct {
	rc    *http.ResponseController
	read  bool
	write bool
	next  time.Time
}

func newTransferDeadlines(w http.ResponseWriter, read bool) *transferDeadlines {
	return &transferDeadlines{rc: http.NewResponseController(w), read: read, write: true}
}

func (d *transferDeadlines) bump() {
	now := time.Now()
	if now.Before(d.next) {
		return
	}
	d.next = now.Add(transferIdle / 8)
	at := now.Add(transferIdle)
	if d.read {
		_ = d.rc.SetReadDeadline(at)
	}
	if d.write {
		_ = d.rc.SetWriteDeadline(at)
	}
}

// respondWithin ends the transfer: the request body is in, and the handler has
// window to process it and write its response.
func (d *transferDeadlines) respondWithin(window time.Duration) {
	_ = d.rc.SetWriteDeadline(time.Now().Add(window))
}

type progressReader struct {
	io.ReadCloser
	d *transferDeadlines
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.ReadCloser.Read(b)
	if n > 0 {
		p.d.bump()
	}
	return n, err
}

type progressWriter struct {
	w io.Writer
	d *transferDeadlines
}

func (p progressWriter) Write(b []byte) (int, error) {
	p.d.bump()
	return p.w.Write(b)
}

// receiveArtifact prepares r.Body for an artifact upload: it refuses (507) one
// whose declared size the server has no room for, caps an undeclared one at
// that room, and keeps the connection open for as long as bytes arrive. It
// returns false when it has already answered.
func (s *Server) receiveArtifact(w http.ResponseWriter, r *http.Request, spooled bool) (*transferDeadlines, int64, bool) {
	limit, measured, err := s.uploadLimit(spooled)
	if err != nil {
		log.Printf("[upload] %v; accepting the upload without a size check", err)
	}
	if measured && r.ContentLength > limit {
		writeError(w, http.StatusInsufficientStorage,
			fmt.Sprintf("upload is %d bytes; the server has room for %d", r.ContentLength, limit))
		return nil, 0, false
	}
	transfer := newTransferDeadlines(w, true)
	transfer.bump()
	r.Body = progressReader{ReadCloser: r.Body, d: transfer}
	if !measured {
		return transfer, -1, true
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return transfer, limit, true
}

// writeUploadTooLarge answers an upload cut by receiveArtifact's cap and
// reports whether err was that.
func writeUploadTooLarge(w http.ResponseWriter, err error, limit int64) bool {
	var tooBig *http.MaxBytesError
	if !errors.As(err, &tooBig) {
		return false
	}
	writeError(w, http.StatusInsufficientStorage,
		fmt.Sprintf("upload exceeds the %d bytes the server has room for", limit))
	return true
}

// serveArtifact streams an artifact to the client, dropping it only if the
// client stops reading for transferIdle.
func serveArtifact(w http.ResponseWriter, artifact io.Reader) {
	d := newTransferDeadlines(w, false)
	d.bump()
	io.CopyBuffer(progressWriter{w: w, d: d}, artifact, make([]byte, 256<<10))
}

// uploadLimit is the largest upload the server has room for, keeping
// uploadDiskReserve free on each disk it lands on: local storage, plus the temp
// dir when the body is spooled there first (twice the upload on one disk when
// both share it). ok is false when free disk could not be measured.
func (s *Server) uploadLimit(spooled bool) (limit int64, ok bool, err error) {
	var dirs []string
	if spooled {
		dirs = append(dirs, os.TempDir())
	}
	if s.config.Storage.Type == "" || s.config.Storage.Type == "local" {
		dirs = append(dirs, s.config.Storage.LocalPath)
	}
	type disk struct {
		free int64
		uses int64
	}
	disks := map[uint64]*disk{}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		dev, free, err := measureDisk(dir)
		if err != nil {
			return 0, false, fmt.Errorf("measure free disk at %s: %w", dir, err)
		}
		if disks[dev] == nil {
			disks[dev] = &disk{free: free}
		}
		disks[dev].uses++
	}
	if len(disks) == 0 {
		return 0, false, nil
	}
	limit = -1
	for _, d := range disks {
		room := (d.free - uploadDiskReserve) / d.uses
		if room < 0 {
			room = 0
		}
		if limit < 0 || room < limit {
			limit = room
		}
	}
	return limit, true, nil
}
