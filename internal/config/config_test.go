package config

import "testing"

func TestLoadS3ReplicatedConfig(t *testing.T) {
	t.Setenv("STORAGE_BACKEND", "s3_replicated")
	t.Setenv("S3_REPLICAS_JSON", `[
		{"name":"dallas","bucket":"strafe-dallas","endpoint":"http://dallas-s3:9000","force_path_style":true},
		{"name":"germany","bucket":"strafe-germany","endpoint":"http://germany-s3:9000","force_path_style":true},
		{"name":"third","bucket":"strafe-third","endpoint":"http://third-s3:9000","force_path_style":true}
	]`)
	t.Setenv("S3_WRITE_QUORUM", "2")
	t.Setenv("S3_LOCAL_REPLICA", "dallas")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.StorageBackend != "s3_replicated" || len(cfg.S3Replicas) != 3 || cfg.S3WriteQuorum != 2 || cfg.S3LocalReplica != "dallas" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}

func TestLoadS3ReplicatedRejectsSingleReplica(t *testing.T) {
	t.Setenv("STORAGE_BACKEND", "s3_replicated")
	t.Setenv("S3_REPLICAS_JSON", `[{"name":"dallas","bucket":"strafe-dallas"}]`)
	if _, err := Load(); err == nil {
		t.Fatalf("expected error for <2 replicas")
	}
}
