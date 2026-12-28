package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrInsufficientReplicas is returned when a write or delete cannot reach the
// configured replica quorum, or a read cannot establish agreement.
var ErrInsufficientReplicas = errors.New("storage: insufficient healthy replicas for quorum")

// NamedReplica pairs a regional replica name (e.g. "dallas", "germany", "third")
// with its underlying Storage backend.
type NamedReplica struct {
	Name  string
	Store replicaStore
}

// Replica writes carry a shared, provider-independent identity. Repairs also
// need a conditional PUT; checking then writing unconditionally is not atomic.
type replicaStore interface {
	Storage
	putObject(ctx context.Context, key string, body io.Reader, contentType, version string, ifMatch, ifNoneMatch *string) (int64, error)
}

// NamedS3Config pairs a replica name with its S3 configuration.
type NamedS3Config struct {
	Name string
	S3   S3Config
}

// ReplicatedOptions controls quorum and local read preference.
type ReplicatedOptions struct {
	// WriteQuorum is the minimum number of replicas that must acknowledge a Put
	// or Delete. Zero defaults to strict majority (len(replicas)/2 + 1).
	WriteQuorum int
	// LocalReplica names the preferred replica to read from first (optional).
	LocalReplica string
}

// Replicated fans writes and deletes out to multiple independent object stores
// with strict-majority agreement on both mutations and reads.
type Replicated struct {
	replicas     []NamedReplica
	writeQuorum  int
	readOrder    []int
	repairSem    chan struct{}
	disableAsync bool
	lockSeed     maphash.Seed
	mutations    [64]sync.Mutex
}

// NewReplicated constructs a quorum-replicated Storage over replicas.
func NewReplicated(replicas []NamedReplica, opts ReplicatedOptions) (*Replicated, error) {
	if len(replicas) < 2 {
		return nil, errors.New("storage: replicated backend requires at least 2 replicas")
	}
	seen := make(map[string]struct{}, len(replicas))
	cleaned := make([]NamedReplica, len(replicas))
	for i, r := range replicas {
		if r.Name == "" || r.Store == nil {
			return nil, fmt.Errorf("storage: replica %d requires non-empty name and store", i)
		}
		if _, dup := seen[r.Name]; dup {
			return nil, fmt.Errorf("storage: duplicate replica name %q", r.Name)
		}
		seen[r.Name] = struct{}{}
		cleaned[i] = r
	}
	quorum := opts.WriteQuorum
	if quorum == 0 {
		quorum = len(cleaned)/2 + 1
	}
	if quorum <= len(cleaned)/2 {
		return nil, fmt.Errorf("storage: quorum %d must be a strict majority of %d replicas", quorum, len(cleaned))
	}
	if quorum > len(cleaned) {
		return nil, fmt.Errorf("storage: write quorum %d exceeds replica count %d", quorum, len(cleaned))
	}

	readOrder := make([]int, 0, len(cleaned))
	if opts.LocalReplica != "" {
		for i, r := range cleaned {
			if r.Name == opts.LocalReplica {
				readOrder = append(readOrder, i)
				break
			}
		}
	}
	for i := range cleaned {
		if len(readOrder) > 0 && readOrder[0] == i {
			continue
		}
		readOrder = append(readOrder, i)
	}

	return &Replicated{
		replicas:    cleaned,
		writeQuorum: quorum,
		readOrder:   readOrder,
		repairSem:   make(chan struct{}, 4),
		lockSeed:    maphash.MakeSeed(),
	}, nil
}

// NewReplicatedS3 builds a Replicated storage backed by multiple S3-compatible
// endpoints. At least WriteQuorum replicas must pass HeadBucket at startup.
func NewReplicatedS3(ctx context.Context, cfgs []NamedS3Config, opts ReplicatedOptions) (*Replicated, error) {
	if len(cfgs) < 2 {
		return nil, errors.New("storage: s3_replicated requires at least 2 replicas")
	}
	replicas := make([]NamedReplica, len(cfgs))
	s3Clients := make([]*S3, len(cfgs))
	for i, c := range cfgs {
		st, err := newS3Client(ctx, c.S3)
		if err != nil {
			return nil, fmt.Errorf("storage: replica %q: %w", c.Name, err)
		}
		replicas[i] = NamedReplica{Name: c.Name, Store: st}
		s3Clients[i] = st
	}
	rep, err := NewReplicated(replicas, opts)
	if err != nil {
		return nil, err
	}

	var healthy int
	var errs []error
	for i, st := range s3Clients {
		if err := st.Ping(ctx); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cfgs[i].Name, err))
			continue
		}
		healthy++
	}
	if healthy < rep.writeQuorum {
		return nil, fmt.Errorf("%w (healthy %d/%d, need %d): %w", ErrInsufficientReplicas, healthy, len(s3Clients), rep.writeQuorum, errors.Join(errs...))
	}
	return rep, nil
}

func (r *Replicated) Name() string {
	return fmt.Sprintf("s3_replicated(%d,quorum=%d)", len(r.replicas), r.writeQuorum)
}

// A deletion occupies the same S3 key as the removed object. Its private
// metadata (never its MIME type or length) identifies it. Even replicas where
// the key was already missing must persist the fence before acknowledging.
const tombstone = "deleted"

type version struct {
	id, contentType string
	size            int64
}

func (info ObjectInfo) version() (version, bool) {
	if info.replicaVersion == tombstone {
		return version{}, false
	}
	id := info.replicaVersion
	if id == "" {
		// Pre-upgrade objects have no Nebula identity. Never compare solely
		// by length, MIME type or a last-modified timestamp.
		if info.ETag == "" {
			return version{}, false
		}
		id = "legacy:" + info.ETag
	}
	return version{id, info.ContentType, info.Size}, true
}

type observation struct {
	idx  int
	info ObjectInfo
	err  error
}

func (o observation) absent() bool {
	return errors.Is(o.err, ErrNotFound) || (o.err == nil && o.info.replicaVersion == tombstone)
}

// Probe replicas concurrently. Foreground reads need not wait for an offline
// minority; maintenance collects all observations to identify its targets.
func (r *Replicated) observe(ctx context.Context, key string, all bool) ([]observation, version, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan observation, len(r.replicas))
	for i, rep := range r.replicas {
		go func() { info, err := rep.Store.Stat(ctx, key); results <- observation{i, info, err} }()
	}
	var obs []observation
	var errs []error
	var winner version
	var misses int
	votes := make(map[version]int)
	for range r.replicas {
		var o observation
		select {
		case <-ctx.Done():
			return obs, version{}, ctx.Err()
		case o = <-results:
		}
		obs = append(obs, o)
		switch {
		case o.absent():
			misses++
		case o.err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", r.replicas[o.idx].Name, o.err))
		default:
			if v, ok := o.info.version(); ok {
				votes[v]++
				if votes[v] == r.writeQuorum {
					winner = v
				}
			}
		}
		if !all && (misses >= r.writeQuorum || winner.id != "") {
			break
		}
	}
	if misses >= r.writeQuorum {
		return obs, version{}, ErrNotFound
	}
	if winner.id != "" {
		return obs, winner, nil
	}
	errs = append(errs, fmt.Errorf("%w: no matching generation or absence quorum (%d/%d absent)", ErrInsufficientReplicas, misses, len(r.replicas)))
	return obs, version{}, errors.Join(errs...)
}

// Keep HTTP validators independent of which provider won the read. A copy
// repaired today is still the upload from yesterday, even though its S3
// Last-Modified is new. For legacy keys only the ETag is authoritative.
func (info ObjectInfo) publicInfo() ObjectInfo {
	info.ModTime = time.Time{}
	if raw, ok := strings.CutPrefix(info.replicaVersion, "v1-"); ok {
		stamp, _, found := strings.Cut(raw, "-")
		if sec, err := strconv.ParseInt(stamp, 10, 64); found && err == nil {
			info.ModTime = time.Unix(sec, 0).UTC()
		}
	}
	if info.replicaVersion != "" {
		if strings.HasPrefix(info.replicaVersion, "legacy:") {
			info.ETag = strings.TrimPrefix(info.replicaVersion, "legacy:")
		} else {
			info.ETag = fmt.Sprintf("\"%s\"", info.replicaVersion)
		}
	}
	return info
}

func (r *Replicated) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	key, err := CleanKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	obs, v, err := r.observe(ctx, key, false)
	if err != nil {
		return ObjectInfo{}, err
	}
	for _, o := range obs {
		if got, ok := o.info.version(); o.err == nil && ok && got == v {
			return o.info.publicInfo(), nil
		}
	}
	return ObjectInfo{}, ErrInsufficientReplicas
}

func (r *Replicated) Open(ctx context.Context, key string, rng *ByteRange) (io.ReadCloser, ObjectInfo, error) {
	key, err := CleanKey(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	obs, v, err := r.observe(ctx, key, false)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	seen := make(map[int]observation, len(obs))
	var missing []observation
	for _, o := range obs {
		seen[o.idx] = o
		if errors.Is(o.err, ErrNotFound) {
			missing = append(missing, o)
		}
	}
	var errs []error
	for _, idx := range r.readOrder {
		o, seenHere := seen[idx]
		got, match := o.info.version()
		if !seenHere || o.err != nil || !match || got != v {
			continue
		}
		rc, info, err := r.replicas[idx].Store.Open(ctx, key, rng)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if got, ok := info.version(); !ok || got != v {
			_ = rc.Close()
			continue
		}
		_, localObserved := seen[r.readOrder[0]]
		if !r.disableAsync && (len(missing) != 0 || !localObserved) {
			r.triggerReadRepair(key, idx, v, missing, !localObserved)
		}
		return rc, info.publicInfo(), nil
	}
	// A GET racing a change may see different metadata than HEAD. No stale
	// bytes, tombstone body, or single-replica 404 may escape the fence.
	if len(errs) == 0 {
		return nil, ObjectInfo{}, fmt.Errorf("%w: agreed generation changed before GET", ErrInsufficientReplicas)
	}
	return nil, ObjectInfo{}, fmt.Errorf("%w: no readable copy of agreed version: %v", ErrInsufficientReplicas, errors.Join(errs...))
}

func (r *Replicated) triggerReadRepair(key string, source int, v version, targets []observation, checkLocal bool) {
	select {
	case r.repairSem <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-r.repairSem }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if checkLocal {
			idx := r.readOrder[0]
			if _, err := r.replicas[idx].Store.Stat(ctx, key); errors.Is(err, ErrNotFound) {
				targets = append(targets, observation{idx: idx, err: err})
			}
		}
		if len(targets) > 0 {
			_ = r.copyKey(ctx, key, source, v, targets, false)
		}
	}()
}

func (r *Replicated) copyKey(ctx context.Context, key string, source int, v version, targets []observation, writersPaused bool) error {
	rc, info, err := r.replicas[source].Store.Open(ctx, key, nil)
	if err != nil {
		return err
	}
	defer rc.Close()
	if got, ok := info.version(); !ok || got != v {
		return errors.New("storage: repair source changed")
	}
	data, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	if int64(len(data)) != info.Size {
		return fmt.Errorf("storage: incomplete repair source: got %d bytes, need %d", len(data), info.Size)
	}
	var errs []error
	for _, o := range targets {
		// A previously absent destination may now contain a new upload or a
		// deletion fence. Never overwrite either based on a stale observation.
		star := "*"
		var match, absent *string
		if errors.Is(o.err, ErrNotFound) {
			absent = &star
		} else if writersPaused && o.err == nil && o.info.ETag != "" {
			match = &o.info.ETag
		} else {
			continue
		}
		_, err := r.replicas[o.idx].Store.putObject(ctx, key, bytes.NewReader(data), info.ContentType, v.id, match, absent)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.replicas[o.idx].Name, err))
		}
	}
	return errors.Join(errs...)
}

// RepairOptions controls explicit anti-entropy reconciliation across replicas.
type RepairOptions struct {
	// PruneMinorityOrphans, when true, deletes keys present on fewer than WriteQuorum
	// replicas (only when all replicas were reachable during the scan), cleaning up
	// objects that were deleted on quorum while a minority replica was offline.
	PruneMinorityOrphans bool
	// WritersPaused is an operator assertion: ALL writers are stopped, including
	// pending mutations. Only then may repair replace an existing object or marker.
	WritersPaused bool
}

// RepairStats summarizes one anti-entropy Repair pass.
type RepairStats struct {
	Scanned  int
	Repaired int
	Pruned   int
	Errors   int
}

// Repair reconciles all keys under prefix across replicas. Every replica must implement
// Lister and at least WriteQuorum replicas must complete listing. Only a quorum-
// confirmed generation can be copied. Online runs fill physically missing keys;
// replacement and pruning require an explicitly quiesced deployment.
func (r *Replicated) Repair(ctx context.Context, prefix string, opts RepairOptions) (RepairStats, error) {
	var stats RepairStats
	if opts.PruneMinorityOrphans && !opts.WritersPaused {
		return stats, errors.New("storage: pruning requires paused writers")
	}
	keys := make(map[string]bool)
	reachable := 0
	for _, rep := range r.replicas {
		lister, ok := rep.Store.(Lister)
		if !ok {
			return stats, fmt.Errorf("storage: replica %q does not support List", rep.Name)
		}
		err := lister.List(ctx, prefix, func(key string) error { keys[key] = true; return nil })
		if err == nil {
			reachable++
		}
	}
	if reachable < r.writeQuorum {
		return stats, fmt.Errorf("%w: listed %d/%d", ErrInsufficientReplicas, reachable, len(r.replicas))
	}
	for key := range keys {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.Scanned++
		// Listing discovers keys, not their current generation or absence.
		obs, v, err := r.observe(ctx, key, true)
		if errors.Is(err, ErrNotFound) {
			if opts.PruneMinorityOrphans && reachable == len(r.replicas) {
				allHealthy := true
				for _, o := range obs {
					if o.err != nil && !o.absent() {
						allHealthy = false
					}
				}
				if !allHealthy {
					continue
				}
				pruned := false
				for _, o := range obs {
					if !o.absent() {
						if o.info.ETag == "" {
							stats.Errors++
							continue
						}
						if err := r.writeFence(ctx, o.idx, key, &o.info.ETag); err != nil {
							stats.Errors++
						} else {
							pruned = true
						}
					}
				}
				if pruned {
					stats.Pruned++
				}
			}
			continue
		}
		if err != nil {
			stats.Errors++
			continue
		}
		source := -1
		var targets []observation
		for _, o := range obs {
			if got, ok := o.info.version(); o.err == nil && ok && got == v {
				source = o.idx
			} else if errors.Is(o.err, ErrNotFound) || (opts.WritersPaused && o.err == nil && o.info.ETag != "") {
				targets = append(targets, o)
			}
		}
		if len(targets) > 0 {
			if err := r.copyKey(ctx, key, source, v, targets, opts.WritersPaused); err != nil {
				stats.Errors++
			} else {
				stats.Repaired++
			}
		}
	}
	return stats, nil
}

// Serialize overlapping writes to a key within this instance. Cross-instance
// readers never trust this lock: they validate persistent replica state.
func (r *Replicated) mutationLock(key string) *sync.Mutex {
	return &r.mutations[maphash.String(r.lockSeed, key)%uint64(len(r.mutations))]
}

func (r *Replicated) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) (int64, error) {
	key, err := CleanKey(key)
	if err != nil {
		return 0, err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return 0, err
	}
	lock := r.mutationLock(key)
	lock.Lock()
	defer lock.Unlock()
	// Time is for HTTP Last-Modified, never for ordering writes across regions.
	version := fmt.Sprintf("v1-%d-%s", time.Now().Unix(), rand.Text())
	err = r.mutate(ctx, func(i int) error {
		_, err := r.replicas[i].Store.putObject(ctx, key, bytes.NewReader(data), contentType, version, nil, nil)
		return err
	})
	// A subquorum generation cannot win reads. An unconditional "rollback"
	// here could instead erase a concurrent, successful same-key mutation.
	if err != nil {
		return 0, err
	}
	return int64(len(data)), nil
}

func (r *Replicated) mutate(ctx context.Context, fn func(int) error) error {
	results := make(chan error, len(r.replicas))
	for i, rep := range r.replicas {
		go func() {
			err := fn(i)
			if err != nil {
				err = fmt.Errorf("%s: %w", rep.Name, err)
			}
			results <- err
		}()
	}
	var failures []error
	for range r.replicas {
		if err := <-results; err != nil {
			failures = append(failures, err)
		}
	}
	if len(r.replicas)-len(failures) < r.writeQuorum {
		return fmt.Errorf("%w: %w", ErrInsufficientReplicas, errors.Join(failures...))
	}
	return nil
}

func (r *Replicated) writeFence(ctx context.Context, idx int, key string, match *string) error {
	// The previous bytes are replaced; the key remains occupied so an in-flight
	// repair using If-None-Match: * cannot refill a deleted replica.
	_, err := r.replicas[idx].Store.putObject(ctx, key, bytes.NewReader(nil), "application/octet-stream", tombstone, match, nil)
	return err
}

func (r *Replicated) Delete(ctx context.Context, key string) error {
	key, err := CleanKey(key)
	if err != nil {
		return err
	}
	lock := r.mutationLock(key)
	lock.Lock()
	defer lock.Unlock()
	// A confirmed 404 is not a successful deletion. Do not allocate a
	// permanent marker for every never-uploaded key someone tries to remove.
	_, _, prior := r.observe(ctx, key, false)
	if errors.Is(prior, ErrNotFound) {
		return ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.mutate(ctx, func(i int) error { return r.writeFence(ctx, i, key, nil) })
}
