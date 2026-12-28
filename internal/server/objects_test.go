package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StrafeChat/nebula/internal/config"
	"github.com/StrafeChat/nebula/internal/storage"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

func httpTestStore(t *testing.T, backend string) storage.Storage {
	t.Helper()
	if backend == "fs" {
		st, err := storage.NewFS(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	db := s3mem.New()
	if err := db.CreateBucket("test"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gofakes3.New(db).Server())
	t.Cleanup(srv.Close)
	st, err := storage.NewS3(t.Context(), storage.S3Config{
		Bucket: "test", Region: "us-east-1", Endpoint: srv.URL,
		ForcePathStyle: true, AccessKeyID: "test", SecretAccessKey: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

type countingStore struct {
	storage.Storage
	opens atomic.Int32
}

func (s *countingStore) Open(ctx context.Context, key string, rng *storage.ByteRange) (io.ReadCloser, storage.ObjectInfo, error) {
	s.opens.Add(1)
	return s.Storage.Open(ctx, key, rng)
}

func httpResult(t *testing.T, srv *Server, method, key, body string, headers ...string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(method, "/v1/"+key, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	res, err := srv.app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(b)
}

func TestObjectReadSemantics(t *testing.T) {
	for _, backend := range []string{"fs", "s3"} {
		t.Run(backend, func(t *testing.T) {
			st := &countingStore{Storage: httpTestStore(t, backend)}
			srv, err := New(&config.Config{BodyLimitBytes: 1024, CacheControlMaxAge: 600, UploadSecret: "test"}, st)
			if err != nil {
				t.Fatal(err)
			}
			const body = "0123456789"
			for _, tc := range []struct{ file, ct string }{
				{"clip.MOV", "video/quicktime"}, {"photo.HeIc", "image/heic"}, {"film.mkv", "video/matroska"},
				{"document.html", "text/html"}, {"unknown.zq123", "application/octet-stream"},
			} {
				key := "attachments/" + tc.file
				put, _ := httpResult(t, srv, "PUT", key, body, "Authorization", "Bearer test", "Content-Type", "application/json")
				if put.StatusCode != 201 {
					t.Fatalf("put %s: %d", key, put.StatusCode)
				}
				get, b := httpResult(t, srv, "GET", key, "")
				head, hb := httpResult(t, srv, "HEAD", key, "")
				if get.StatusCode != 200 || b != body || head.StatusCode != 200 || hb != "" {
					t.Fatalf("%s: GET=%d %q HEAD=%d %q", key, get.StatusCode, b, head.StatusCode, hb)
				}
				if got, _, _ := mime.ParseMediaType(get.Header.Get("Content-Type")); got != tc.ct {
					t.Errorf("%s type = %q, want %q", key, got, tc.ct)
				}
				if backend == "s3" {
					info, err := st.Stat(t.Context(), key)
					if err != nil || info.ContentType != get.Header.Get("Content-Type") {
						t.Errorf("%s stored type = %q, err=%v", key, info.ContentType, err)
					}
				}
				disp, params, _ := mime.ParseMediaType(get.Header.Get("Content-Disposition"))
				if tc.ct == "text/html" || tc.ct == "application/octet-stream" {
					if disp != "attachment" || params["filename"] != tc.file {
						t.Errorf("%s disposition %q filename %q", key, disp, params["filename"])
					}
				} else if disp != "" {
					t.Errorf("%s should play inline, got %q", key, disp)
				}
				for _, h := range []string{"Content-Type", "Content-Length", "Content-Disposition", "Accept-Ranges", "Cache-Control", "ETag", "Last-Modified"} {
					if get.Header.Get(h) != head.Header.Get(h) {
						t.Errorf("%s %s: GET=%q HEAD=%q", key, h, get.Header.Get(h), head.Header.Get(h))
					}
				}
				if get.Header.Get("Accept-Ranges") != "bytes" || head.Header.Get("Content-Length") != strconv.Itoa(len(body)) {
					t.Errorf("%s missing range/size: %v", key, head.Header)
				}
			}

			const key = "attachments/clip.MOV"
			head, _ := httpResult(t, srv, "HEAD", key, "")
			tag, modified := head.Header.Get("ETag"), head.Header.Get("Last-Modified")
			if backend == "fs" && !strings.HasPrefix(tag, `W/"`) || backend == "s3" && !strings.HasPrefix(tag, `"`) {
				t.Fatalf("unexpected %s validator: %q", backend, tag)
			}
			if tag == "" || modified == "" || head.Header.Get("Cache-Control") != "public, max-age=600" {
				t.Fatalf("missing cache headers: %v", head.Header)
			}
			mt, err := http.ParseTime(modified)
			if err != nil {
				t.Fatal(err)
			}
			old := mt.Add(-time.Hour).Format(http.TimeFormat)
			weak := "W/" + strings.TrimPrefix(tag, "W/")
			type readCase struct {
				name, method       string
				headers            []string
				status             int
				body, contentRange string
			}
			cases := []readCase{
				{"head ignores range", "HEAD", []string{"Range", "bytes=1-3"}, 200, "", ""},
				{"weak or list match", "GET", []string{"If-None-Match", `"old,tag", ` + weak, "Range", "bytes=100-"}, 304, "", ""},
				{"repeated header", "GET", []string{"If-None-Match", `"old"`, "If-None-Match", tag}, 304, "", ""},
				{"wildcard", "HEAD", []string{"If-None-Match", "*"}, 304, "", ""},
				{"modified since same second", "GET", []string{"If-Modified-Since", modified}, 304, "", ""},
				{"modified since stale", "GET", []string{"If-Modified-Since", old}, 200, body, ""},
				{"invalid date ignored", "GET", []string{"If-Modified-Since", "bad"}, 200, body, ""},
				{"nonmatch ignores date", "GET", []string{"If-None-Match", `"other"`, "If-Modified-Since", modified}, 200, body, ""},
				{"if-match first", "GET", []string{"If-Match", `"wrong"`, "If-None-Match", "*"}, 412, "", ""},
				{"if-match ignores date", "GET", []string{"If-Match", "*", "If-Unmodified-Since", old}, 200, body, ""},
				{"weak if-match", "HEAD", []string{"If-Match", weak}, 412, "", ""},
				{"unmodified since", "GET", []string{"If-Unmodified-Since", old}, 412, "", ""},
				{"unknown range unit", "GET", []string{"Range", "items=1-3"}, 200, body, ""},
				{"unsupported multirange", "GET", []string{"Range", "bytes=0-1,4-5"}, 200, body, ""},
				{"single range", "GET", []string{"Range", "bytes=1-3"}, 206, "123", "bytes 1-3/10"},
				{"suffix range", "GET", []string{"Range", "bytes=-2"}, 206, "89", "bytes 8-9/10"},
				{"unsatisfiable", "GET", []string{"Range", "bytes=20-"}, 416, "", "bytes */10"},
				{"stale if-range", "GET", []string{"Range", "bytes=20-", "If-Range", old}, 200, body, ""},
				{"same if-range date", "GET", []string{"Range", "bytes=-2", "If-Range", modified}, 206, "89", "bytes 8-9/10"},
				{"weak if-range", "GET", []string{"Range", "bytes=1-3", "If-Range", weak}, 200, body, ""},
			}
			if strings.HasPrefix(tag, `"`) {
				cases = append(cases, readCase{"strong if-range", "GET", []string{"Range", "bytes=1-3", "If-Range", tag}, 206, "123", "bytes 1-3/10"})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					before := st.opens.Load()
					res, data := httpResult(t, srv, tc.method, key, "", tc.headers...)
					if res.StatusCode != tc.status || data != tc.body || res.Header.Get("Content-Range") != tc.contentRange {
						t.Fatalf("got %d %q Content-Range=%q, want %d %q %q", res.StatusCode, data, res.Header.Get("Content-Range"), tc.status, tc.body, tc.contentRange)
					}
					if tc.body == "" && st.opens.Load() != before {
						t.Errorf("opened object body for %s %d", tc.method, tc.status)
					}
					if tc.status == 304 && (res.Header.Get("Cache-Control") != "public, max-age=600" || res.Header.Get("ETag") != tag) {
						t.Errorf("lost validators: %v", res.Header)
					}
					if tc.status == 206 && res.Header.Get("Content-Length") != fmt.Sprint(len(tc.body)) {
						t.Errorf("wrong partial response length: %s", res.Header.Get("Content-Length"))
					}
				})
			}
		})
	}
}

// Simulate an atomic PUT replacing the object immediately after a reader's Stat.
type replaceBeforeOpen struct {
	storage.Storage
	replace func() error
}

func (s *replaceBeforeOpen) Open(ctx context.Context, key string, rng *storage.ByteRange) (io.ReadCloser, storage.ObjectInfo, error) {
	if s.replace != nil {
		err := s.replace()
		s.replace = nil
		if err != nil {
			return nil, storage.ObjectInfo{}, err
		}
	}
	return s.Storage.Open(ctx, key, rng)
}

func TestReplacedObjectUsesCurrentRangeAndLength(t *testing.T) {
	st := &replaceBeforeOpen{Storage: httpTestStore(t, "fs")}
	const key = "attachments/test.mov"
	put := func(text string) error {
		_, err := st.Put(t.Context(), key, strings.NewReader(text), int64(len(text)), "video/quicktime")
		return err
	}
	if err := put("old"); err != nil {
		t.Fatal(err)
	}
	st.replace = func() error { return put("replaced") }
	srv, err := New(&config.Config{BodyLimitBytes: 1024}, st)
	if err != nil {
		t.Fatal(err)
	}
	res, body := httpResult(t, srv, "GET", key, "", "Range", "bytes=-2")
	if res.StatusCode != 206 || body != "ed" || res.Header.Get("Content-Range") != "bytes 6-7/8" {
		t.Fatalf("got %d %q %q", res.StatusCode, body, res.Header.Get("Content-Range"))
	}
	head, _ := httpResult(t, srv, "HEAD", key, "")
	if res.Header.Get("ETag") != head.Header.Get("ETag") {
		t.Fatal("returned stale ETag after replacement")
	}
}

type failedStatStore struct {
	storage.Storage
	err error
}

func (s failedStatStore) Stat(context.Context, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, s.err
}

func TestQuorumUncertaintyReturns503Not404(t *testing.T) {
	// Even a combined error with one missing reply is not a confirmed delete.
	st := failedStatStore{Storage: httpTestStore(t, "fs"), err: errors.Join(storage.ErrNotFound, storage.ErrInsufficientReplicas)}
	srv, err := New(&config.Config{BodyLimitBytes: 1024, CacheControlMaxAge: 600}, st)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "HEAD"} {
		res, _ := httpResult(t, srv, method, "attachments/file.mov", "")
		if res.StatusCode != 503 || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s ambiguous quorum: %d %q", method, res.StatusCode, res.Header.Get("Cache-Control"))
		}
	}
	st.err = storage.ErrNotFound
	srv, err = New(&config.Config{BodyLimitBytes: 1024}, st)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := httpResult(t, srv, "GET", "attachments/file.mov", "")
	if res.StatusCode != 404 {
		t.Fatalf("confirmed absence: %d", res.StatusCode)
	}
}
