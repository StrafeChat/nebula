package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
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
	replicas    []NamedReplica
	writeQuorum int
	readOrder   []int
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
	notFound := 0
	var errs []error
	for _, idx := range r.readOrder {
		rc, info, err := r.replicas[idx].Store.Open(ctx, key, rng)
		if err == nil {
			return rc, info, nil
		}
		if errors.Is(err, ErrNotFound) {
			notFound++
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", r.replicas[idx].Name, err))
	}
	if notFound >= r.writeQuorum {
		return nil, ObjectInfo{}, ErrNotFound
	}
	if len(errs) > 0 {
		return nil, ObjectInfo{}, fmt.Errorf("%w: %w", ErrInsufficientReplicas, errors.Join(errs...))
	}
	return nil, ObjectInfo{}, ErrNotFound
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
