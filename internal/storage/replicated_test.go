package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var errReplicaDown = errors.New("replica unavailable")

type memObj struct {
	data        []byte
	contentType string
	modTime     time.Time
}

type fakeReplica struct {
	name string
	down atomic.Bool

	mu   sync.Mutex
	objs map[string]memObj
	hits atomic.Int32
}

func newFakeReplica(name string) *fakeReplica {
	return &fakeReplica{name: name, objs: make(map[string]memObj)}
}

func (f *fakeReplica) Name() string { return f.name }

func (f *fakeReplica) Stat(_ context.Context, key string) (ObjectInfo, error) {
	f.hits.Add(1)
	if f.down.Load() {
		return ObjectInfo{}, errReplicaDown
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objs[key]
	if !ok {
		return ObjectInfo{}, ErrNotFound
	}
	return ObjectInfo{Size: int64(len(o.data)), ModTime: o.modTime, ContentType: o.contentType}, nil
}

func (f *fakeReplica) Open(_ context.Context, key string, rng *ByteRange) (io.ReadCloser, ObjectInfo, error) {
	f.hits.Add(1)
	if f.down.Load() {
		return nil, ObjectInfo{}, errReplicaDown
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objs[key]
	if !ok {
		return nil, ObjectInfo{}, ErrNotFound
	}
	info := ObjectInfo{Size: int64(len(o.data)), ModTime: o.modTime, ContentType: o.contentType}
	data := o.data
	if rng != nil {
		start, end := rng.Start, rng.End
		if end >= int64(len(data)) {
			end = int64(len(data)) - 1
		}
		data = data[start : end+1]
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(data))), info, nil
}

func (f *fakeReplica) Put(_ context.Context, key string, body io.Reader, _ int64, contentType string) (int64, error) {
	if f.down.Load() {
		return 0, errReplicaDown
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	f.objs[key] = memObj{data: b, contentType: contentType, modTime: time.Now().UTC()}
	f.mu.Unlock()
	return int64(len(b)), nil
}

func (f *fakeReplica) Delete(_ context.Context, key string) error {
	if f.down.Load() {
		return errReplicaDown
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objs[key]; !ok {
		return ErrNotFound
	}
	delete(f.objs, key)
	return nil
}

func (f *fakeReplica) has(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objs[key]
	return ok
}

func (f *fakeReplica) List(_ context.Context, prefix string, fn func(key string) error) error {
	if f.down.Load() {
		return errReplicaDown
	}
	f.mu.Lock()
	var keys []string
	for k := range f.objs {
		if prefix == "" || strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	f.mu.Unlock()
	for _, k := range keys {
		if err := fn(k); err != nil {
			return err
		}
	}
	return nil
}

func TestReplicatedThreeWayQuorumFailoverAndRollback(t *testing.T) {
	ctx := context.Background()
	dallas := newFakeReplica("dallas")
	germany := newFakeReplica("germany")
	third := newFakeReplica("third")

	rep, err := NewReplicated([]NamedReplica{
		{Name: "dallas", Store: dallas},
		{Name: "germany", Store: germany},
		{Name: "third", Store: third},
	}, ReplicatedOptions{LocalReplica: "dallas"})
	if err != nil {
		t.Fatalf("NewReplicated: %v", err)
	}

	// Normal 3/3 put, local read preference, and byte-range open.
	payload := []byte("hello replicated regional storage")
	n, err := rep.Put(ctx, "attachments/1/msg.bin", bytes.NewReader(payload), int64(len(payload)), "application/octet-stream")
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("Put: n=%d err=%v", n, err)
	}
	if !dallas.has("attachments/1/msg.bin") || !germany.has("attachments/1/msg.bin") || !third.has("attachments/1/msg.bin") {
		t.Fatalf("expected object on all 3 replicas")
	}

	rc, info, err := rep.Open(ctx, "attachments/1/msg.bin", &ByteRange{Start: 6, End: 15})
	if err != nil {
		t.Fatalf("Open range: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "replicated" || info.Size != int64(len(payload)) {
		t.Fatalf("range read=%q size=%d", got, info.Size)
	}
	if dallas.hits.Load() != 1 || germany.hits.Load() != 0 {
		t.Fatalf("expected local read from dallas first, hits d=%d g=%d", dallas.hits.Load(), germany.hits.Load())
	}

	// Dallas outage (1 of 3 down): read fails over to germany, put succeeds with 2/3 quorum.
	dallas.down.Store(true)
	if _, err := rep.Stat(ctx, "attachments/1/msg.bin"); err != nil {
		t.Fatalf("Stat with dallas down: %v", err)
	}
	if germany.hits.Load() == 0 {
		t.Fatalf("expected failover read to hit germany")
	}
	if _, err := rep.Put(ctx, "attachments/2/survive.bin", bytes.NewReader([]byte("ok")), 2, "text/plain"); err != nil {
		t.Fatalf("Put with 2/3 replicas healthy: %v", err)
	}
	if !germany.has("attachments/2/survive.bin") || !third.has("attachments/2/survive.bin") {
		t.Fatalf("expected surviving replicas to hold object")
	}

	// Majority outage (2 of 3 down): Put fails closed AND rolls back the lone healthy replica.
	germany.down.Store(true)
	if _, err := rep.Put(ctx, "attachments/3/fail.bin", bytes.NewReader([]byte("nope")), 4, "text/plain"); !errors.Is(err, ErrInsufficientReplicas) {
		t.Fatalf("Put under majority outage: got %v, want ErrInsufficientReplicas", err)
	}
	if third.has("attachments/3/fail.bin") {
		t.Fatalf("sub-quorum Put must roll back partial write on surviving lone replica")
	}

	// Stat/Open for a missing key under majority outage returns ErrInsufficientReplicas (never false 404).
	if _, err := rep.Stat(ctx, "attachments/does-not-exist.bin"); !errors.Is(err, ErrInsufficientReplicas) {
		t.Fatalf("Stat under majority outage: got %v, want ErrInsufficientReplicas", err)
	}

	// Delete under majority outage fails closed.
	if err := rep.Delete(ctx, "attachments/2/survive.bin"); !errors.Is(err, ErrInsufficientReplicas) {
		t.Fatalf("Delete under majority outage: got %v, want ErrInsufficientReplicas", err)
	}

	// Restore germany (2/3 healthy): Delete reaches quorum and succeeds.
	germany.down.Store(false)
	if err := rep.Delete(ctx, "attachments/2/survive.bin"); err != nil {
		t.Fatalf("Delete with 2/3 healthy: %v", err)
	}
	if germany.has("attachments/2/survive.bin") || third.has("attachments/2/survive.bin") {
		t.Fatalf("expected object deleted on both healthy replicas")
	}

	// Deleting an absent key when all replicas agree absent returns ErrNotFound.
	dallas.down.Store(false)
	if err := rep.Delete(ctx, "attachments/never-existed.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete absent: got %v, want ErrNotFound", err)
	}

	// Traversal keys are rejected before touching replicas.
	if _, err := rep.Put(ctx, "../escape", bytes.NewReader([]byte("x")), 1, ""); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Put invalid key: got %v, want ErrInvalidKey", err)
	}
}

func TestReplicatedConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	rep, err := NewReplicated([]NamedReplica{
		{Name: "a", Store: newFakeReplica("a")},
		{Name: "b", Store: newFakeReplica("b")},
		{Name: "c", Store: newFakeReplica("c")},
	}, ReplicatedOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "avatars/shared.png"
			if _, err := rep.Put(ctx, key, bytes.NewReader([]byte("pngdata")), 7, "image/png"); err != nil {
				t.Errorf("Put %d: %v", i, err)
			}
			if rc, _, err := rep.Open(ctx, key, nil); err == nil {
				_, _ = io.ReadAll(rc)
				_ = rc.Close()
			}
		}(i)
	}
	wg.Wait()
}

func TestReplicatedAntiEntropyRepairAndZombieSafety(t *testing.T) {
	ctx := context.Background()
	stlouis := newFakeReplica("stlouis")
	germany := newFakeReplica("germany")
	third := newFakeReplica("third")

	rep, err := NewReplicated([]NamedReplica{
		{Name: "stlouis", Store: stlouis},
		{Name: "germany", Store: germany},
		{Name: "third", Store: third},
	}, ReplicatedOptions{LocalReplica: "stlouis"})
	if err != nil {
		t.Fatal(err)
	}
	rep.disableAsync = true

	// 1. Write object A on all 3, then take stlouis offline and delete A (quorum delete on germany+third).
	// stlouis still holds a stale zombie copy of A.
	if _, err := rep.Put(ctx, "attachments/deleted.bin", bytes.NewReader([]byte("gone")), 4, "text/plain"); err != nil {
		t.Fatal(err)
	}
	stlouis.down.Store(true)
	if err := rep.Delete(ctx, "attachments/deleted.bin"); err != nil {
		t.Fatalf("quorum Delete while stlouis down: %v", err)
	}

	// 2. While stlouis is still offline, write object B (quorum write on germany+third).
	if _, err := rep.Put(ctx, "attachments/missed.bin", bytes.NewReader([]byte("catchup")), 7, "application/octet-stream"); err != nil {
		t.Fatalf("quorum Put while stlouis down: %v", err)
	}

	// 3. Bring stlouis back online and run Repair without pruning:
	//    - missed.bin (2/3 present) MUST be copied onto stlouis.
	//    - deleted.bin (1/3 zombie on stlouis) MUST NOT be resurrected onto germany/third.
	stlouis.down.Store(false)
	stats, err := rep.Repair(ctx, "attachments/", RepairOptions{PruneMinorityOrphans: false})
	if err != nil {
		t.Fatalf("Repair: %v", err)
	}
	if stats.Repaired != 1 || stats.Pruned != 0 || stats.Errors != 0 {
		t.Fatalf("unexpected Repair stats: %+v", stats)
	}
	if !stlouis.has("attachments/missed.bin") {
		t.Fatalf("expected missed.bin repaired onto stlouis")
	}
	if germany.has("attachments/deleted.bin") || third.has("attachments/deleted.bin") {
		t.Fatalf("Repair must NEVER resurrect quorum-deleted zombie object")
	}

	// 4. Run Repair with PruneMinorityOrphans=true (all 3 reachable): zombie deleted.bin is pruned from stlouis.
	stats, err = rep.Repair(ctx, "attachments/", RepairOptions{PruneMinorityOrphans: true})
	if err != nil {
		t.Fatalf("Repair with prune: %v", err)
	}
	if stats.Pruned != 1 || stats.Repaired != 0 || stats.Errors != 0 {
		t.Fatalf("unexpected prune stats: %+v", stats)
	}
	if stlouis.has("attachments/deleted.bin") {
		t.Fatalf("expected minority zombie pruned from stlouis")
	}

	// 5. Read-repair heals a quorum-present object asynchronously when local replica misses it.
	rep.disableAsync = false
	_ = stlouis.Delete(ctx, "attachments/missed.bin")
	rc, _, err := rep.Open(ctx, "attachments/missed.bin", nil)
	if err != nil {
		t.Fatalf("Open failover: %v", err)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stlouis.has("attachments/missed.bin") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !stlouis.has("attachments/missed.bin") {
		t.Fatalf("expected background read-repair to heal stlouis")
	}
}
