package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/StrafeChat/nebula/internal/buildinfo"
	"github.com/StrafeChat/nebula/internal/config"
	"github.com/StrafeChat/nebula/internal/middleware"
	"github.com/StrafeChat/nebula/internal/storage"
	"github.com/gofiber/fiber/v3"
	fiberrecover "github.com/gofiber/fiber/v3/middleware/recover"
)

type Server struct {
	cfg *config.Config
	app *fiber.App
	st  storage.Storage
}

func New(cfg *config.Config, st storage.Storage) (*Server, error) {
	f := fiber.New(fiber.Config{
		BodyLimit: cfg.BodyLimitBytes,
		AppName:   "nebula",
		// Uploads are streamed straight into the store instead of being buffered whole in
		// memory first; with a 25 MB default limit and a bucket behind us that matters.
		StreamRequestBody: true,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
		Concurrency:       4096,
	})
	f.Use(fiberrecover.New())
	f.Use(middleware.SecurityHeaders())
	f.Use(middleware.CORS(cfg.CORSOrigins))

	s := &Server{cfg: cfg, app: f, st: st}
	s.routes()
	return s, nil
}

func (s *Server) routes() {
	s.app.Get("/health", s.handleHealth)
	s.app.Get("/", s.handleRoot)

	s.app.All("/v1/*", s.handleV1Object)
}

func (s *Server) handleHealth(c fiber.Ctx) error {
	return c.JSON(fiber.Map{"ok": true, "service": "nebula", "storage": s.st.Name()})
}

func (s *Server) handleRoot(c fiber.Ctx) error {
	return c.JSON(fiber.Map{
		"service":  "nebula",
		"version":  buildinfo.Version(),
		"revision": buildinfo.Commit(),
		"role":     "strafe asset host / cdn",
		"objects":  "/v1/<path>",
		"storage":  s.st.Name(),
	})
}

func objectKeyFromPath(p string) string {
	k := strings.TrimPrefix(p, "/v1/")
	return strings.Trim(k, "/")
}

func (s *Server) handleV1Object(c fiber.Ctx) error {
	key := objectKeyFromPath(c.Path())
	if key == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "missing object key"})
	}

	switch c.Method() {
	case http.MethodGet:
		return s.serveObject(c, key, false)
	case http.MethodHead:
		return s.serveObject(c, key, true)
	case http.MethodPut:
		return s.putObject(c, key)
	case http.MethodDelete:
		return s.deleteObject(c, key)
	default:
		return c.SendStatus(http.StatusMethodNotAllowed)
	}
}

// contentTypeFor derives the type from the key's extension for both backends, so an
// object is served the same way wherever it lives - and so the "force download" decision
// below cannot be steered by a Content-Type an uploader chose.
func contentTypeFor(key string) string {
	// Go's extended MIME database comes from the host, which may be empty in a
	// minimal container. Don't make media playback depend on the base image.
	ext := strings.ToLower(path.Ext(key))
	switch ext {
	case ".mov":
		return "video/quicktime"
	case ".heic":
		return "image/heic"
	case ".mkv":
		return "video/matroska"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func (s *Server) serveObject(c fiber.Ctx, key string, headOnly bool) error {
	ctx := c.Context()
	info, err := s.st.Stat(ctx, key)
	if err != nil {
		return s.storageError(c, key, err)
	}

	var body io.ReadCloser
	status, rng := selectRead(c, info, headOnly)
	for attempt := 0; !headOnly && (status == http.StatusOK || status == http.StatusPartialContent); attempt++ {
		if attempt == 2 { // Bound retries if another writer continuously replaces this key.
			return c.SendStatus(http.StatusServiceUnavailable)
		}
		var actual storage.ObjectInfo
		body, actual, err = s.st.Open(ctx, key, rng)
		if err != nil {
			return s.storageError(c, key, err)
		}
		// A PUT or replica failover can change the representation between Stat and
		// Open. Never send new bytes with an old validator, range or length.
		if info.Size == actual.Size && info.ModTime.Equal(actual.ModTime) && info.ETag == actual.ETag {
			break
		}
		info = actual
		nextStatus, nextRange := selectRead(c, info, false)
		sameRange := (rng == nil && nextRange == nil) || (rng != nil && nextRange != nil && *rng == *nextRange)
		if nextStatus == status && sameRange {
			break
		}
		_ = body.Close()
		body = nil
		status, rng = nextStatus, nextRange
	}

	c.Status(status)
	if tag := readETag(info); tag != "" {
		c.Set("ETag", tag)
	}
	if !info.ModTime.IsZero() {
		c.Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	}
	if status == http.StatusRequestedRangeNotSatisfiable {
		c.Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
		return nil
	}
	if status == http.StatusPreconditionFailed {
		return nil
	}
	if s.cfg.CacheControlMaxAge > 0 {
		c.Set("Cache-Control", fmt.Sprintf("public, max-age=%d", s.cfg.CacheControlMaxAge))
	}
	if status == http.StatusNotModified {
		return nil
	}

	ct := contentTypeFor(key)
	c.Set("Content-Type", ct)
	c.Set("Accept-Ranges", "bytes")
	s.setDisposition(c, key, ct)
	contentLen := info.Size
	if rng != nil {
		contentLen = rng.End - rng.Start + 1
		c.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.Start, rng.End, info.Size))
	}
	c.Set("Content-Length", strconv.FormatInt(contentLen, 10))
	if headOnly {
		return nil // SendStatus would synthesize "OK", overwriting Content-Length.
	}
	if contentLen >= 0 && contentLen <= int64(int(^uint(0)>>1)) {
		return c.SendStream(body, int(contentLen))
	}
	return c.SendStream(body)
}

// setDisposition forces user-uploaded message attachments that a browser would *execute*
// rather than display (HTML, SVG with scripts, unknown binaries) to download. Images,
// video, audio, PDFs and plain text render inline as expected.
func (s *Server) setDisposition(c fiber.Ctx, key, ct string) {
	if strings.HasPrefix(key, "attachments/") && !inlineSafe(ct) {
		c.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(key)}))
	}
}

func (s *Server) storageError(c fiber.Ctx, key string, err error) error {
	switch {
	case errors.Is(err, storage.ErrInvalidKey):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid key"})
	case errors.Is(err, storage.ErrInsufficientReplicas):
		// Lack of quorum is not proof of absence. Do not send a cacheable 404,
		// and let callers distinguish a temporary outage from an internal error.
		log.Printf("nebula: %s %q: %v", c.Method(), key, err)
		c.Set("Cache-Control", "no-store")
		return c.SendStatus(http.StatusServiceUnavailable)
	case errors.Is(err, storage.ErrNotFound):
		return c.SendStatus(http.StatusNotFound)
	}
	log.Printf("nebula: %s %q: %v", c.Method(), key, err)
	return c.SendStatus(http.StatusInternalServerError)
}

// parseRange understands "bytes=start-end", "bytes=start-" and "bytes=-suffix". Returns
// (nil, true) when there is no usable range and the whole object should be served, and
// (nil, false) when the header is present but unsatisfiable.
func parseRange(h string, size int64) (*storage.ByteRange, bool) {
	if h == "" || strings.Contains(h, ",") {
		return nil, true
	}
	unit, spec, ok := strings.Cut(h, "=")
	if !ok {
		return nil, false
	}
	if !strings.EqualFold(unit, "bytes") {
		return nil, true // Ignore unknown range units (RFC 9110 §14.2).
	}
	if strings.ContainsRune(spec, '+') {
		return nil, false
	}
	start, end, found := strings.Cut(spec, "-")
	if !found {
		return nil, false
	}
	var r storage.ByteRange
	switch {
	case start == "" && end != "":
		n, err := strconv.ParseInt(end, 10, 64)
		if err != nil || n <= 0 || size <= 0 {
			return nil, false
		}
		if n > size {
			n = size
		}
		r = storage.ByteRange{Start: size - n, End: size - 1}
	case start != "":
		a, err := strconv.ParseInt(start, 10, 64)
		if err != nil || a < 0 || a >= size {
			return nil, false
		}
		b := size - 1
		if end != "" {
			if b, err = strconv.ParseInt(end, 10, 64); err != nil || b < a {
				return nil, false
			}
			if b > size-1 {
				b = size - 1
			}
		}
		r = storage.ByteRange{Start: a, End: b}
	default:
		return nil, false
	}
	return &r, true
}

func inlineSafe(contentType string) bool {
	ct := strings.ToLower(contentType)
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if ct == "image/svg+xml" {
		return false
	}
	return strings.HasPrefix(ct, "image/") ||
		strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/") ||
		ct == "application/pdf" ||
		ct == "text/plain"
}

func (s *Server) putObject(c fiber.Ctx, key string) error {
	if s.cfg.UploadSecret == "" {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{
			"error": "uploads are disabled (UPLOAD_SECRET not set)",
		})
	}
	if !constantTimeBearer(c.Get("Authorization"), s.cfg.UploadSecret) {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}

	size := int64(-1)
	if n, err := strconv.ParseInt(c.Get("Content-Length"), 10, 64); err == nil && n >= 0 {
		size = n
	}
	n, err := s.st.Put(c.Context(), key, requestBodyReader(c), size, contentTypeFor(key))
	if err != nil {
		return s.storageError(c, key, err)
	}

	w := map[string]interface{}{
		"key":   key,
		"bytes": n,
		"path":  "/v1/" + key,
	}
	b, err := json.Marshal(w)
	if err != nil {
		return c.SendStatus(http.StatusInternalServerError)
	}
	c.Set("Content-Type", "application/json; charset=utf-8")
	return c.Status(http.StatusCreated).Send(b)
}

func (s *Server) deleteObject(c fiber.Ctx, key string) error {
	if s.cfg.UploadSecret == "" {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{
			"error": "deletes are disabled (UPLOAD_SECRET not set)",
		})
	}
	if !constantTimeBearer(c.Get("Authorization"), s.cfg.UploadSecret) {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if err := s.st.Delete(c.Context(), key); err != nil {
		return s.storageError(c, key, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

func requestBodyReader(c fiber.Ctx) io.Reader {
	if r := c.RequestCtx().RequestBodyStream(); r != nil {
		return r
	}
	return bytes.NewReader(c.Body())
}

func constantTimeBearer(authHeader, secret string) bool {
	if secret == "" {
		return false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return false
	}
	token := strings.TrimSpace(authHeader[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1
}

func (s *Server) ListenAndShutdown() error {
	addr := ":" + s.cfg.Port
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	errc := make(chan error, 1)
	go func() { errc <- s.app.Listen(addr) }()
	select {
	case err := <-errc:
		return err
	case <-stop:
	}

	log.Printf("nebula: shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.app.ShutdownWithContext(ctx)
}
