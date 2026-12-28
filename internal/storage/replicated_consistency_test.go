package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

const mediaKey = "attachments/1/movie.mov"

func mustReplicated(t *testing.T, replicas []NamedReplica, local string) *Replicated {
	t.Helper()
	r, err := NewReplicated(replicas, ReplicatedOptions{LocalReplica: local})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustPut(t *testing.T, r *Replicated, data string) {
	t.Helper()
	if _, err := r.Put(t.Context(), mediaKey, strings.NewReader(data), int64(len(data)), "video/quicktime"); err != nil {
		t.Fatal(err)
	}
}

func assertReadError(t *testing.T, r *Replicated, want error) {
	t.Helper()
	if info, err := r.Stat(t.Context(), mediaKey); !errors.Is(err, want) || info != (ObjectInfo{}) {
		t.Fatalf("Stat: %+v, %v; want %v", info, err, want)
	}
	for _, rng := range []*ByteRange{nil, {Start: 0, End: 1}} {
		rc, info, err := r.Open(t.Context(), mediaKey, rng)
		if rc != nil || info != (ObjectInfo{}) || !errors.Is(err, want) {
			t.Fatalf("Open(%v): body=%v info=%+v err=%v; want %v", rng, rc, info, err, want)
		}
		if want == ErrInsufficientReplicas && errors.Is(err, ErrNotFound) {
			t.Fatal("outage became a 404")
		}
	}
}

func TestQuorumDeleteRestartAndRecreate(t *testing.T) {
	a, b, c := newFakeReplica("a"), newFakeReplica("b"), newFakeReplica("c")
	stores := []NamedReplica{{"a", a}, {"b", b}, {"c", c}}
	r := mustReplicated(t, stores, "c")
	mustPut(t, r, "OLD!")
	old, err := r.Stat(t.Context(), mediaKey)
	if err != nil {
		t.Fatal(err)
	}
	c.down.Store(true)
	if err := r.Delete(t.Context(), mediaKey); err != nil {
		t.Fatal(err)
	}
	c.down.Store(false)
	if !c.has(mediaKey) {
		t.Fatal("test requires a stale copy")
	}
	for _, local := range []string{"a", "c"} {
		restarted := mustReplicated(t, stores, local)
		assertReadError(t, restarted, ErrNotFound)
	}
	// The stale copy plus one tombstone and one timeout are not evidence
	// for either existence or absence.
	b.down.Store(true)
	assertReadError(t, r, ErrInsufficientReplicas)
	a.down.Store(true)
	assertReadError(t, r, ErrInsufficientReplicas)
	a.down.Store(false)
	b.down.Store(false)

	// Recreate at the same path and size while the stale replica is away.
	c.down.Store(true)
	mustPut(t, r, "NEW!")
	c.down.Store(false)
	restarted := mustReplicated(t, stores, "c")
	current, err := restarted.Stat(t.Context(), mediaKey)
	if err != nil || current.ETag == old.ETag {
		t.Fatalf("recreate validator: %v %v", current, err)
	}
	rc, info, err := restarted.Open(t.Context(), mediaKey, &ByteRange{Start: 0, End: 2})
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || string(data) != "NEW" || info.ETag != current.ETag || info.Size != 4 {
		t.Fatalf("recreate range: %q %+v %v", data, info, err)
	}
	b.down.Store(true)
	assertReadError(t, restarted, ErrInsufficientReplicas) // equally sized old and new are not two votes
	b.down.Store(false)
	stats, err := restarted.Repair(t.Context(), "attachments/", RepairOptions{WritersPaused: true})
	if err != nil || stats.Repaired != 1 || stats.Errors != 0 {
		t.Fatalf("repair recreated object: %+v %v", stats, err)
	}
	b.down.Store(true)
	if _, err := restarted.Stat(t.Context(), mediaKey); err != nil {
		t.Fatal("repair did not recover quorum:", err)
	}
}

type blockedRepair struct {
	*fakeReplica
	started, release chan struct{}
}

func (b *blockedRepair) putObject(ctx context.Context, key string, body io.Reader, typ, id string, match, absent *string) (int64, error) {
	if absent != nil {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return b.fakeReplica.putObject(ctx, key, body, typ, id, match, absent)
}

// Model two independent Nebula processes. The repair already has old bytes in
// memory when a DELETE on an intersecting quorum finishes on the other process.
func TestPendingRepairCannotUndoLaterMutation(t *testing.T) {
	for _, action := range []string{"delete", "replace"} {
		t.Run(action, func(t *testing.T) {
			a, b := newFakeReplica("a"), newFakeReplica("b")
			c := &blockedRepair{newFakeReplica("c"), make(chan struct{}), make(chan struct{})}
			stores := []NamedReplica{{"a", a}, {"b", b}, {"c", c}}
			reader, writer := mustReplicated(t, stores, "c"), mustReplicated(t, stores, "c")
			c.down.Store(true)
			mustPut(t, writer, "OLD!")
			c.down.Store(false)
			info, err := reader.Stat(t.Context(), mediaKey)
			if err != nil {
				t.Fatal(err)
			}
			v, _ := info.version()
			done := make(chan error, 1)
			go func() {
				done <- reader.copyKey(t.Context(), mediaKey, 0, v, []observation{{idx: 2, err: ErrNotFound}}, false)
			}()
			<-c.started
			a.down.Store(true)
			if action == "delete" {
				if err := writer.Delete(t.Context(), mediaKey); err != nil {
					t.Fatal(err)
				}
			} else {
				mustPut(t, writer, "NEW!")
			}
			a.down.Store(false)
			close(c.release)
			if err := <-done; err == nil {
				t.Fatal("delayed conditional write was not fenced")
			}
			if action == "delete" {
				assertReadError(t, reader, ErrNotFound)
			} else {
				rc, _, err := reader.Open(t.Context(), mediaKey, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer rc.Close()
				data, err := io.ReadAll(rc)
				if err != nil || string(data) != "NEW!" {
					t.Fatalf("replayed obsolete bytes: %q, %v", data, err)
				}
			}
		})
	}
}

type bodyTracker struct {
	*strings.Reader
	closed bool
}

func (b *bodyTracker) Close() error { b.closed = true; return nil }

type swappedOnGet struct {
	*fakeReplica
	body *bodyTracker
}

func (s *swappedOnGet) Open(context.Context, string, *ByteRange) (io.ReadCloser, ObjectInfo, error) {
	s.body = &bodyTracker{Reader: strings.NewReader("wrong")}
	return s.body, ObjectInfo{Size: 5, ContentType: "video/quicktime", replicaVersion: "changed-after-head"}, nil
}

func TestGETChecksReturnedGenerationBeforeExposingBody(t *testing.T) {
	a, b := &swappedOnGet{fakeReplica: newFakeReplica("a")}, &swappedOnGet{fakeReplica: newFakeReplica("b")}
	r := mustReplicated(t, []NamedReplica{{"a", a}, {"b", b}}, "a")
	mustPut(t, r, "right")
	rc, _, err := r.Open(t.Context(), mediaKey, nil)
	if rc != nil || !errors.Is(err, ErrInsufficientReplicas) || !a.body.closed || !b.body.closed {
		t.Fatalf("changed body exposed or unclosed: rc=%v err=%v", rc, err)
	}
}

func TestReplicaProtocolOnS3(t *testing.T) {
	a, b, c := newTestS3(t, "a"), newTestS3(t, "b"), newTestS3(t, "c")
	stores := []NamedReplica{{"a", a}, {"b", b}, {"c", c}}
	// Existing objects with matching strong S3 ETags remain readable.
	for _, s := range []*S3{a, b, c} {
		if _, err := s.Put(t.Context(), mediaKey, strings.NewReader("old"), 3, "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	r := mustReplicated(t, stores, "c")
	if _, err := r.Stat(t.Context(), mediaKey); err != nil {
		t.Fatal(err)
	}
	mustPut(t, r, "live")
	info, err := a.Stat(t.Context(), mediaKey)
	if err != nil || info.replicaVersion == "" {
		t.Fatalf("missing S3 metadata: %+v %v", info, err)
	}
	if err := r.Delete(t.Context(), mediaKey); err != nil {
		t.Fatal(err)
	}
	marker, err := a.Stat(t.Context(), mediaKey)
	if err != nil || marker.Size != 0 || marker.replicaVersion != tombstone {
		t.Fatalf("marker not persisted: %+v %v", marker, err)
	}
	// A delayed repair must send a real S3 If-None-Match: *, not a HEAD-then-PUT.
	star := "*"
	if _, err := a.putObject(t.Context(), mediaKey, bytes.NewBufferString("live"), "video/quicktime", info.replicaVersion, nil, &star); err == nil {
		t.Fatal("S3 conditional repair overwrote marker")
	}
	// Reinstall a minority copy to simulate a region that missed this DELETE.
	if _, err := c.putObject(t.Context(), mediaKey, bytes.NewBufferString("live"), "video/quicktime", info.replicaVersion, nil, nil); err != nil {
		t.Fatal(err)
	}
	assertReadError(t, mustReplicated(t, stores, "c"), ErrNotFound)
	stats, err := r.Repair(t.Context(), "attachments/", RepairOptions{WritersPaused: true, PruneMinorityOrphans: true})
	if err != nil || stats.Pruned != 1 || stats.Errors != 0 {
		t.Fatalf("S3 guarded prune: %+v %v", stats, err)
	}
}

func TestNonIntersectingQuorumRejected(t *testing.T) {
	r := []NamedReplica{{"a", newFakeReplica("a")}, {"b", newFakeReplica("b")}, {"c", newFakeReplica("c")}, {"d", newFakeReplica("d")}}
	for _, n := range []int{1, 2, -1, 5} {
		if _, err := NewReplicated(r, ReplicatedOptions{WriteQuorum: n}); err == nil {
			t.Errorf("accepted quorum %d", n)
		}
	}
}

type slowPut struct {
	*fakeReplica
	started, release chan struct{}
}

func (b *slowPut) putObject(ctx context.Context, key string, body io.Reader, typ, id string, match, absent *string) (int64, error) {
	if id != tombstone && absent == nil {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return b.fakeReplica.putObject(ctx, key, body, typ, id, match, absent)
}

func TestOverlappingLocalPutThenDelete(t *testing.T) {
	slow := &slowPut{newFakeReplica("c"), make(chan struct{}), make(chan struct{})}
	stores := []NamedReplica{{"a", newFakeReplica("a")}, {"b", newFakeReplica("b")}, {"c", slow}}
	writer := mustReplicated(t, stores, "c")
	put, del := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := writer.Put(t.Context(), mediaKey, strings.NewReader("old"), 3, "text/plain")
		put <- err
	}()
	<-slow.started
	go func() { del <- writer.Delete(t.Context(), mediaKey) }()
	close(slow.release)
	if err := <-put; err != nil {
		t.Fatal(err)
	}
	if err := <-del; err != nil {
		t.Fatal(err)
	}
	assertReadError(t, mustReplicated(t, stores, "c"), ErrNotFound)
	for _, replica := range stores {
		info, err := replica.Store.Stat(t.Context(), mediaKey)
		if err != nil || info.replicaVersion != tombstone {
			t.Fatalf("%s missed later DELETE: %+v %v", replica.Name, info, err)
		}
	}
}

func TestEmptyLiveObjectIsNotADeletion(t *testing.T) {
	stores := []NamedReplica{{"a", newFakeReplica("a")}, {"b", newFakeReplica("b")}, {"c", newFakeReplica("c")}}
	r := mustReplicated(t, stores, "c")
	mustPut(t, r, "")
	rc, info, err := r.Open(t.Context(), mediaKey, nil)
	if err != nil || rc == nil || info.Size != 0 {
		t.Fatalf("empty live object: body=%v info=%+v err=%v", rc, info, err)
	}
	rc.Close()
	if err := r.Delete(t.Context(), mediaKey); err != nil {
		t.Fatal(err)
	}
	assertReadError(t, r, ErrNotFound)
	if err := r.Delete(t.Context(), mediaKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat DELETE: %v", err)
	}
}

func TestPublicValidatorsAreStableAcrossRegionalRepair(t *testing.T) {
	a, b, c := newFakeReplica("a"), newFakeReplica("b"), newFakeReplica("c")
	stores := []NamedReplica{{"a", a}, {"b", b}, {"c", c}}
	r := mustReplicated(t, stores, "c")
	mustPut(t, r, "same")
	original, err := r.Stat(t.Context(), mediaKey)
	if err != nil || original.ModTime.IsZero() {
		t.Fatalf("no shared upload timestamp: %+v, %v", original, err)
	}
	for i, store := range []*fakeReplica{a, b, c} {
		store.mu.Lock()
		o := store.objs[mediaKey]
		o.modTime = time.Unix(int64(i)+1, 0)
		store.objs[mediaKey] = o
		store.mu.Unlock()
	}
	head, err := r.Stat(t.Context(), mediaKey)
	if err != nil {
		t.Fatal(err)
	}
	rc, get, err := r.Open(t.Context(), mediaKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if !head.ModTime.Equal(original.ModTime) || !get.ModTime.Equal(original.ModTime) || get.ETag != head.ETag {
		t.Fatalf("provider changed HTTP validators: before=%+v HEAD=%+v GET=%+v", original, head, get)
	}
	for _, s := range []*fakeReplica{a, b, c} {
		if _, err := s.Put(t.Context(), mediaKey, strings.NewReader("legacy"), 6, "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	head, err = r.Stat(t.Context(), mediaKey)
	if err != nil || !head.ModTime.IsZero() || head.ETag == "" {
		t.Fatalf("legacy validators: %+v, %v", head, err)
	}
}
