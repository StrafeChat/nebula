package server

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/StrafeChat/nebula/internal/storage"
	"github.com/gofiber/fiber/v3"
)

// Filesystem metadata isn't a byte-for-byte identity, so its validator must be
// weak. Keep a bucket's opaque ETag intact (including multipart upload tags).
func readETag(info storage.ObjectInfo) string {
	if info.ETag != "" || info.ModTime.IsZero() {
		return info.ETag
	}
	return fmt.Sprintf(`W/"%x-%x"`, info.ModTime.UnixNano(), info.Size)
}

func readDate(c fiber.Ctx, header string) (time.Time, bool) {
	v := c.Get(header)
	if v == "" {
		return time.Time{}, false
	}
	t, err := http.ParseTime(v)
	return t, err == nil
}

// selectRead applies the preconditions in RFC 9110 §13.2.2 order to an
// existing object. Range is a GET-only modifier, evaluated after preconditions.
func selectRead(c fiber.Ctx, info storage.ObjectInfo, head bool) (int, *storage.ByteRange) {
	tag := readETag(info)
	mtime := info.ModTime.Truncate(time.Second)
	if fields := c.Request().Header.PeekAll("If-Match"); len(fields) != 0 {
		if !tagListMatches(fields, tag, false) {
			return http.StatusPreconditionFailed, nil
		}
	} else if t, ok := readDate(c, "If-Unmodified-Since"); ok && !mtime.IsZero() && mtime.After(t) {
		return http.StatusPreconditionFailed, nil
	}
	if fields := c.Request().Header.PeekAll("If-None-Match"); len(fields) != 0 {
		if tagListMatches(fields, tag, true) {
			return http.StatusNotModified, nil
		}
	} else if t, ok := readDate(c, "If-Modified-Since"); ok && !mtime.IsZero() && !mtime.After(t) {
		return http.StatusNotModified, nil
	}
	if head || c.Get("Range") == "" {
		return http.StatusOK, nil
	}
	if v := c.Get("If-Range"); v != "" {
		date, err := http.ParseTime(v)
		strongTag := strings.HasPrefix(tag, `"`) && v == tag
		if !strongTag && (err != nil || mtime.IsZero() || !date.Equal(mtime)) {
			return http.StatusOK, nil
		}
	}
	rng, ok := parseRange(c.Get("Range"), info.Size)
	if !ok {
		return http.StatusRequestedRangeNotSatisfiable, nil
	}
	if rng != nil {
		return http.StatusPartialContent, rng
	}
	return http.StatusOK, nil
}

// An opaque entity tag can itself contain commas; splitting on commas would
// misread a valid list. Weak comparison ignores W/ on either side.
func tagListMatches(fields [][]byte, current string, weak bool) bool {
	if weak {
		current = strings.TrimPrefix(current, "W/")
	}
	for _, field := range fields {
		s := strings.TrimSpace(string(field))
		if s == "*" {
			return true
		}
		for s != "" {
			s = strings.TrimLeft(s, ", \t")
			isWeak := strings.HasPrefix(s, "W/")
			s = strings.TrimPrefix(s, "W/")
			if !strings.HasPrefix(s, `"`) {
				break
			}
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				break
			}
			etag := s[:end+2]
			s = strings.TrimLeft(s[end+2:], " \t")
			if s != "" && s[0] != ',' {
				break
			}
			if (weak || !isWeak) && etag == current {
				return true
			}
		}
	}
	return false
}
