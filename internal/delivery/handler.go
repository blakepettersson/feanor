package delivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/blakepettersson/feanor/internal/bundle"
	"github.com/blakepettersson/feanor/internal/templates"
)

// downloadTimeout bounds sending one archive (at most bundle.MaxBytes of
// content, compressed), so a stalled client can't hold the connection.
const downloadTimeout = 5 * time.Minute

// afterSendTimeout bounds recording a finished download (marking the link
// used, registering the draft), which runs even if the client has gone.
const afterSendTimeout = 10 * time.Second

// ErrStale marks a Prepare error that a new preview fixes (the name was
// taken, the template changed); any other error may pass, so the caller is
// told to run the command again.
var ErrStale = errors.New("the preview no longer holds")

// Prepared is a delivery ready to send: its files, and Register, which
// records the project once the caller has every byte.
type Prepared struct {
	Files    []templates.File
	Register func(ctx context.Context) error
}

// Handler serves GET /deliveries/{handle}: it renders the delivery's
// preview again, checks the archive against the digest the caller was
// shown, sends it, and registers the project. Any replica can serve any
// link, since only the record is shared.
type Handler struct {
	Store Store
	// Prepare renders a preview ID again and checks the project can still
	// be registered (scaffold.Service.Deliver); createdBy is who asked for
	// the link.
	Prepare func(ctx context.Context, previewID, createdBy string) (Prepared, error)
	// Audit records a download; it must not fail the response.
	Audit func(ctx context.Context, action, subject string, details map[string]any)
	Now   func() time.Time
	Log   *slog.Logger
}

func (h Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now().UTC()
}

// fail writes a plain-text error; the one-liner prints it, so it says what
// to do next.
func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = fmt.Fprintln(w, "feanor: "+msg)
}

func validHandle(s string) bool {
	return len(s) == handleLen && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
	})
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A "GET" route also matches HEAD, whose body net/http discards while
	// Write still succeeds, so a HEAD would use the link up unseen.
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "download links answer GET only")
		return
	}
	handle := r.PathValue("handle")
	if !validHandle(handle) {
		fail(w, http.StatusNotFound, "no such download link; call create_project again")
		return
	}
	hash := HashHandle(handle)
	d, err := h.Store.GetDelivery(r.Context(), hash)
	if errors.Is(err, ErrNotFound) {
		fail(w, http.StatusNotFound, "no such download link; call create_project again")
		return
	}
	if err != nil {
		h.Log.Error("delivery lookup", "err", err)
		fail(w, http.StatusInternalServerError, "couldn't look up the download link; try again")
		return
	}
	now := h.now()
	switch {
	case !d.UsedAt.IsZero():
		fail(w, http.StatusGone, "this download link was already used; call create_project again for a new one")
		return
	case !now.Before(d.ExpiresAt):
		fail(w, http.StatusGone, "this download link expired; call create_project again for a new one")
		return
	}
	prep, err := h.Prepare(r.Context(), d.PreviewID, d.CreatedBy)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// Rendering didn't finish, which says nothing about the preview.
		fail(w, http.StatusServiceUnavailable, "the project couldn't be rendered in time; run the command again")
		return
	}
	if errors.Is(err, ErrStale) {
		fail(w, http.StatusConflict, "the project can't be delivered ("+err.Error()+"); preview it again")
		return
	}
	if err != nil {
		// The link isn't used up, so trying again costs nothing. The error
		// stays in the log: it may be the catalog's, which an anonymous link
		// holder has no business reading.
		h.Log.Error("delivery prepare", "name", d.Name, "err", err)
		fail(w, http.StatusServiceUnavailable, "the project couldn't be prepared; run the command again, and preview it again if that keeps failing")
		return
	}
	a, err := bundle.Build(prep.Files)
	if err != nil {
		fail(w, http.StatusConflict, "the project can't be packed ("+err.Error()+"); preview it again")
		return
	}
	// Rendering is deterministic, so this only differs if the template's
	// files or this server's Go build changed since create.
	if a.Digest != d.Digest {
		fail(w, http.StatusConflict, "the archive no longer matches the digest you were shown; preview the project again")
		return
	}
	// The connection's own clock, not h.Now: a deadline is wall time.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(downloadTimeout))
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(a.Bytes)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.Name + ".tar.gz"}))
	_, err = w.Write(a.Bytes)
	if err == nil {
		// Write only fills net/http's buffer; flush so a client that has
		// gone fails here rather than after the link is used up.
		err = http.NewResponseController(w).Flush()
	}
	completed := err == nil
	details := map[string]any{"name": d.Name, "archive_digest": d.Digest, "completed": completed}
	if completed {
		// Only a full send uses the link up and registers the project, so a
		// dropped download can be retried until it expires.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), afterSendTimeout)
		if err := h.Store.MarkUsed(ctx, hash, h.now()); err != nil {
			h.Log.Error("delivery mark used", "err", err)
		}
		if err := prep.Register(ctx); err != nil {
			// The caller has the project; only the catalog entry is missing.
			h.Log.Error("delivery register", "name", d.Name, "err", err)
			details["register_error"] = err.Error()
		}
		cancel()
	}
	h.Audit(r.Context(), "project.downloaded", d.Name, details)
}
