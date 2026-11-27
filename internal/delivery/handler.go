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

// prepareTimeout bounds rendering and packing an archive again, which
// takes seconds.
const prepareTimeout = 2 * time.Minute

// claimFor is how long a download holds its link: longer than rendering,
// sending and recording can take together, each bounded above, so a hold
// never passes while its download runs. A replica that dies mid-download
// frees the link when it passes.
const claimFor = prepareTimeout + downloadTimeout + afterSendTimeout + time.Minute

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

// refusal is an answer that sends no archive: a status, and what the caller
// does next, which the one-liner prints.
type refusal struct {
	code  int
	msg   string
	allow string // the Allow header, for a refused method
}

// The decisions ServeHTTP makes, as pure functions: each returns the
// refusal to send, or nil to carry on (prepareRefusal only runs on an
// error, so it always refuses).

var notFound = refusal{code: http.StatusNotFound, msg: "no such download link; call create_project again"}

// requestRefusal checks the request itself. Only GET: a "GET" route also
// matches HEAD, whose body net/http discards while Write still succeeds, so
// a HEAD would use the link up unseen.
func requestRefusal(method, handle string) *refusal {
	switch {
	case method != http.MethodGet:
		return &refusal{code: http.StatusMethodNotAllowed, msg: "download links answer GET only", allow: http.MethodGet}
	case !validHandle(handle):
		nf := notFound
		return &nf
	}
	return nil
}

// linkRefusal checks the stored link at now: used once, or past its expiry.
func linkRefusal(d Delivery, now time.Time) *refusal {
	switch {
	case !d.UsedAt.IsZero():
		return &refusal{code: http.StatusGone, msg: "this download link was already used; call create_project again for a new one"}
	case !now.Before(d.ExpiresAt):
		return &refusal{code: http.StatusGone, msg: "this download link expired; call create_project again for a new one"}
	}
	return nil
}

// prepareRefusal answers a failed Prepare, and says whether to log the
// error, which the caller isn't shown.
func prepareRefusal(err error) (refusal, bool) {
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		// Rendering didn't finish, which says nothing about the preview.
		return refusal{code: http.StatusServiceUnavailable, msg: "the project couldn't be rendered in time; run the command again"}, false
	case errors.Is(err, ErrStale):
		return refusal{code: http.StatusConflict, msg: "the project can't be delivered (" + err.Error() + "); preview it again"}, false
	}
	// The link isn't used up, so trying again costs nothing.
	return refusal{code: http.StatusServiceUnavailable, msg: "the project couldn't be prepared; run the command again, and preview it again if that keeps failing"}, true
}

// archiveRefusal checks the archive built for the link against the digest
// the caller was shown. Rendering is deterministic, so it only differs if
// the template's files or this server's Go build changed since create.
func archiveRefusal(a bundle.Archive, err error, want string) *refusal {
	switch {
	case err != nil:
		return &refusal{code: http.StatusConflict, msg: "the project can't be packed (" + err.Error() + "); preview it again"}
	case a.Digest != want:
		return &refusal{code: http.StatusConflict, msg: "the archive no longer matches the digest you were shown; preview the project again"}
	}
	return nil
}

// claimRefused answers a download that couldn't start (Store.ClaimDelivery).
func (h Handler) claimRefused(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUsed):
		fail(w, http.StatusGone, "this download link was already used; call create_project again for a new one")
	case errors.Is(err, ErrExpired):
		fail(w, http.StatusGone, "this download link expired; call create_project again for a new one")
	case errors.Is(err, ErrBusy):
		fail(w, http.StatusConflict, "this download link is being downloaded already; wait for that to finish, or run the command again in a few minutes")
	case errors.Is(err, ErrExhausted):
		fail(w, http.StatusGone, fmt.Sprintf("this download link was tried %d times; call create_project again for a new one", MaxAttempts))
	case errors.Is(err, ErrNotFound):
		nf := notFound
		fail(w, nf.code, nf.msg)
	default:
		h.Log.Error("delivery claim", "err", err)
		fail(w, http.StatusInternalServerError, "couldn't look up the download link; try again")
	}
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	refuse := func(rf *refusal) bool {
		if rf == nil {
			return false
		}
		if rf.allow != "" {
			w.Header().Set("Allow", rf.allow)
		}
		fail(w, rf.code, rf.msg)
		return true
	}
	handle := r.PathValue("handle")
	if refuse(requestRefusal(r.Method, handle)) {
		return
	}
	hash := HashHandle(handle)
	d, err := h.Store.GetDelivery(r.Context(), hash)
	if errors.Is(err, ErrNotFound) {
		nf := notFound
		refuse(&nf)
		return
	}
	if err != nil {
		h.Log.Error("delivery lookup", "err", err)
		fail(w, http.StatusInternalServerError, "couldn't look up the download link; try again")
		return
	}
	if refuse(linkRefusal(d, h.now())) {
		return
	}
	// Held before rendering, so a second request for the link neither sends
	// it again nor renders it too.
	now := h.now()
	until := now.Add(claimFor)
	if err := h.Store.ClaimDelivery(r.Context(), hash, now, until); err != nil {
		h.claimRefused(w, err)
		return
	}
	// Until the link is used, any way out gives it back, so it can be tried
	// again at once.
	used := false
	defer func() {
		if !used {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), afterSendTimeout)
			defer cancel()
			if err := h.Store.ReleaseDelivery(ctx, hash, until); err != nil {
				h.Log.Error("delivery release", "err", err)
			}
		}
	}()
	pctx, cancel := context.WithTimeout(r.Context(), prepareTimeout)
	defer cancel()
	prep, err := h.Prepare(pctx, d.PreviewID, d.CreatedBy)
	if err != nil {
		rf, logIt := prepareRefusal(err)
		if logIt {
			// The error stays in the log: it may be the catalog's, which an
			// anonymous link holder has no business reading.
			h.Log.Error("delivery prepare", "name", d.Name, "err", err)
		}
		refuse(&rf)
		return
	}
	a, err := bundle.Build(prep.Files)
	if refuse(archiveRefusal(a, err, d.Digest)) {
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
		// The caller has the project: the link is spent even if marking it
		// fails, so the hold isn't released, and keeps the link until it
		// passes. Past that, an unmarked link could be fetched again,
		// within MaxAttempts; the error is logged.
		used = true
		// Only a full send uses the link up and registers the project, so a
		// dropped download can be retried until it expires.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), afterSendTimeout)
		if err := h.Store.MarkUsed(ctx, hash, h.now(), until); err != nil {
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
