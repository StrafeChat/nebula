package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	"github.com/StrafeChat/nebula/internal/config"
	"github.com/StrafeChat/nebula/internal/storage"
	"github.com/joho/godotenv"
)

func main() {
	prefix := flag.String("prefix", "", "optional key prefix to reconcile (e.g. attachments/)")
	prune := flag.Bool("prune-orphans", false, "delete minority-only objects left behind by quorum deletes while a replica was offline (requires all replicas reachable)")
	paused := flag.Bool("writers-paused", false, "confirm all writers are stopped; allow replacing divergent copies and pruning orphan payloads")
	timeout := flag.Duration("timeout", 30*time.Minute, "overall timeout for the repair pass")
	flag.Parse()

	if err := godotenv.Load(); err != nil && !os.IsNotExist(err) {
		log.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.StorageBackend != "s3_replicated" {
		log.Fatalf("nebula-sync requires STORAGE_BACKEND=s3_replicated, got %q", cfg.StorageBackend)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	replicas := make([]storage.NamedS3Config, len(cfg.S3Replicas))
	for i, r := range cfg.S3Replicas {
		replicas[i] = storage.NamedS3Config{
			Name: r.Name,
			S3: storage.S3Config{
				Bucket:          r.Bucket,
				Region:          r.Region,
				Endpoint:        r.Endpoint,
				Prefix:          r.Prefix,
				AccessKeyID:     r.AccessKeyID,
				SecretAccessKey: r.SecretAccessKey,
				ForcePathStyle:  r.ForcePathStyle,
			},
		}
	}
	rep, err := storage.NewReplicatedS3(ctx, replicas, storage.ReplicatedOptions{
		WriteQuorum:  cfg.S3WriteQuorum,
		LocalReplica: cfg.S3LocalReplica,
	})
	if err != nil {
		log.Fatal(err)
	}

	stats, err := rep.Repair(ctx, *prefix, storage.RepairOptions{PruneMinorityOrphans: *prune, WritersPaused: *paused})
	if err != nil {
		log.Fatalf("nebula-sync failed: %v", err)
	}
	log.Printf("nebula-sync complete: scanned=%d repaired=%d pruned=%d errors=%d", stats.Scanned, stats.Repaired, stats.Pruned, stats.Errors)
	if stats.Errors > 0 {
		os.Exit(1)
	}
}
