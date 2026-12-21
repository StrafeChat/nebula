package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// ErrInsufficientReplicas is returned when a write or delete cannot reach the
// configured replica quorum (fail-closed behavior).
var ErrInsufficientReplicas = errors.New("storage: insufficient healthy replicas for quorum")

// NamedReplica pairs a regional replica name (e.g. "dallas", "germany", "third")
// with its underlying Storage backend.
type NamedReplica struct {
	Name  string
	Store Storage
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
// with quorum enforcement, rolls back failed sub-quorum puts, and fails over
// reads across healthy replicas while distinguishing true ErrNotFound from outages.
type Replicated struct {
	replicas     []NamedReplica
	writeQuorum  int
	readOrder    []int
	repairSem    chan struct{}
	disableAsync bool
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
	if quorum <= 0 {
		quorum = len(cleaned)/2 + 1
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

func (r *Replicated) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	key, err := CleanKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	notFound := 0
	var errs []error
	for _, idx := range r.readOrder {
		info, err := r.replicas[idx].Store.Stat(ctx, key)
		if err == nil {
			return info, nil
		}
		if errors.Is(err, ErrNotFound) {
			notFound++
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", r.replicas[idx].Name, err))
	}
	if notFound >= r.writeQuorum {
		return ObjectInfo{}, ErrNotFound
	}
	if len(errs) > 0 {
		return ObjectInfo{}, fmt.Errorf("%w: %w", ErrInsufficientReplicas, errors.Join(errs...))
	}
	return ObjectInfo{}, ErrNotFound
}

func (r *Replicated) Open(ctx context.Context, key string, rng *ByteRange) (io.ReadCloser, ObjectInfo, error) {
	key, err := CleanKey(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	var missing []int
	var errs []error
	for _, idx := range r.readOrder {
		rc, info, err := r.replicas[idx].Store.Open(ctx, key, rng)
		if err == nil {
			if len(missing) > 0 && !r.disableAsync {
				r.triggerReadRepair(key, idx, missing)
			}
			return rc, info, nil
		}
		if errors.Is(err, ErrNotFound) {
			missing = append(missing, idx)
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", r.replicas[idx].Name, err))
	}
	if len(missing) >= r.writeQuorum {
		return nil, ObjectInfo{}, ErrNotFound
	}
	if len(errs) > 0 {
		return nil, ObjectInfo{}, fmt.Errorf("%w: %w", ErrInsufficientReplicas, errors.Join(errs...))
	}
	return nil, ObjectInfo{}, ErrNotFound
}

// triggerReadRepair asynchronously copies key from sourceIdx onto missing replicas,
// only if at least writeQuorum replicas hold the key (preventing resurrection of
// quorum-deleted objects).
func (r *Replicated) triggerReadRepair(key string, sourceIdx int, missing []int) {
	select {
	case r.repairSem <- struct{}{}:
	default:
		return
	}
	targets := append([]int(nil), missing...)
	go func() {
		defer func() { <-r.repairSem }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Confirm quorum presence before repairing so a 1-of-3 deleted orphan is never resurrected.
		present := 0
		for i := range r.replicas {
			if _, err := r.replicas[i].Store.Stat(ctx, key); err == nil {
				present++
			}
		}
		if present < r.writeQuorum {
			return
		}
		_ = r.copyKey(ctx, key, sourceIdx, targets)
	}()
}

func (r *Replicated) copyKey(ctx context.Context, key string, sourceIdx int, targets []int) error {
	rc, info, err := r.replicas[sourceIdx].Store.Open(ctx, key, nil)
	if err != nil {
		return err
	}
	data, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil {
		return readErr
	}
	var errs []error
	for _, idx := range targets {
		if _, err := r.replicas[idx].Store.Put(ctx, key, bytes.NewReader(data), int64(len(data)), info.ContentType); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.replicas[idx].Name, err))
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
}

// RepairStats summarizes one anti-entropy Repair pass.
type RepairStats struct {
	Scanned  int
	Repaired int
	Pruned   int
	Errors   int
}

// Repair reconciles all keys under prefix across replicas. Every replica must implement
// Lister and at least WriteQuorum replicas must complete listing. Keys present on at
// least WriteQuorum replicas are copied onto any reachable replica missing them; keys
// present on fewer than WriteQuorum replicas are never copied (preventing zombie
// resurrection) and are pruned when PruneMinorityOrphans is set and all replicas responded.
func (r *Replicated) Repair(ctx context.Context, prefix string, opts RepairOptions) (RepairStats, error) {
	var stats RepairStats
	reachable := make([]bool, len(r.replicas))
	presentOn := make(map[string]map[int]struct{})
	reachableCount := 0
	var listErrs []error

	for i, rep := range r.replicas {
		lister, ok := rep.Store.(Lister)
		if !ok {
			return stats, fmt.Errorf("storage: replica %q does not support List", rep.Name)
		}
		err := lister.List(ctx, prefix, func(key string) error {
			m := presentOn[key]
			if m == nil {
				m = make(map[int]struct{}, len(r.replicas))
				presentOn[key] = m
			}
			m[i] = struct{}{}
			return nil
		})
		if err != nil {
			listErrs = append(listErrs, fmt.Errorf("%s: %w", rep.Name, err))
			continue
		}
		reachable[i] = true
		reachableCount++
	}
	if reachableCount < r.writeQuorum {
		return stats, fmt.Errorf("%w (listed %d/%d, need %d): %w", ErrInsufficientReplicas, reachableCount, len(r.replicas), r.writeQuorum, errors.Join(listErrs...))
	}

	allReachable := reachableCount == len(r.replicas)
	for key, holders := range presentOn {
		stats.Scanned++
		if len(holders) >= r.writeQuorum {
			sourceIdx := -1
			var missing []int
			for i := range r.replicas {
				if !reachable[i] {
					continue
				}
				if _, ok := holders[i]; ok {
					if sourceIdx < 0 {
						sourceIdx = i
					}
				} else {
					missing = append(missing, i)
				}
			}
			if len(missing) == 0 || sourceIdx < 0 {
				continue
			}
			if err := r.copyKey(ctx, key, sourceIdx, missing); err != nil {
				stats.Errors++
			} else {
				stats.Repaired++
			}
			continue
		}
		if opts.PruneMinorityOrphans && allReachable {
			prunedAny := false
			for idx := range holders {
				if err := r.replicas[idx].Store.Delete(ctx, key); err != nil && !errors.Is(err, ErrNotFound) {
					stats.Errors++
				} else {
					prunedAny = true
				}
			}
			if prunedAny {
				stats.Pruned++
			}
		}
	}
	return stats, nil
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
	dataLen := int64(len(data))

	type result struct {
		idx int
		n   int64
		err error
	}
	resCh := make(chan result, len(r.replicas))
	var wg sync.WaitGroup
	for i := range r.replicas {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			n, putErr := r.replicas[idx].Store.Put(ctx, key, bytes.NewReader(data), dataLen, contentType)
			resCh <- result{idx: idx, n: n, err: putErr}
		}(i)
	}
	wg.Wait()
	close(resCh)

	var succeeded []int
	var errs []error
	var written int64
	for res := range resCh {
		if res.err == nil {
			succeeded = append(succeeded, res.idx)
			written = res.n
		} else {
			errs = append(errs, fmt.Errorf("%s: %w", r.replicas[res.idx].Name, res.err))
		}
	}

	if len(succeeded) < r.writeQuorum {
		// Fail closed: best-effort rollback of any partial writes that did not reach quorum.
		for _, idx := range succeeded {
			_ = r.replicas[idx].Store.Delete(context.Background(), key)
		}
		return 0, fmt.Errorf("%w (wrote %d/%d, need %d): %w", ErrInsufficientReplicas, len(succeeded), len(r.replicas), r.writeQuorum, errors.Join(errs...))
	}
	return written, nil
}

func (r *Replicated) Delete(ctx context.Context, key string) error {
	key, err := CleanKey(key)
	if err != nil {
		return err
	}

	type result struct {
		idx int
		err error
	}
	resCh := make(chan result, len(r.replicas))
	var wg sync.WaitGroup
	for i := range r.replicas {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resCh <- result{idx: idx, err: r.replicas[idx].Store.Delete(ctx, key)}
		}(i)
	}
	wg.Wait()
	close(resCh)

	deleted := 0
	notFound := 0
	var errs []error
	for res := range resCh {
		switch {
		case res.err == nil:
			deleted++
		case errors.Is(res.err, ErrNotFound):
			notFound++
		default:
			errs = append(errs, fmt.Errorf("%s: %w", r.replicas[res.idx].Name, res.err))
		}
	}

	if deleted+notFound < r.writeQuorum {
		return fmt.Errorf("%w (confirmed %d/%d, need %d): %w", ErrInsufficientReplicas, deleted+notFound, len(r.replicas), r.writeQuorum, errors.Join(errs...))
	}
	if deleted == 0 && notFound == len(r.replicas) {
		return ErrNotFound
	}
	if deleted == 0 && notFound >= r.writeQuorum && len(errs) == 0 {
		return ErrNotFound
	}
	return nil
}
