package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Port               string
	UploadSecret       string
	BodyLimitBytes     int
	CORSOrigins        []string
	CacheControlMaxAge int // seconds for successful GET/HEAD

	// StorageBackend is "fs" (default: files under DataDir), "s3" (one S3-compatible
	// bucket), or "s3_replicated" (quorum-replicated multi-region S3 buckets).
	StorageBackend string
	DataDir        string
	S3             S3Config
	S3Replicas     []S3ReplicaConfig
	S3WriteQuorum  int
	S3LocalReplica string

	// SeedEmoji, when true (the default), copies the bundled Unicode emoji sets into the
	// store on start so the web client renders emoji from this instance rather than a
	// third-party CDN. EmojiAssetsDir is where those bundled files live in the image.
	SeedEmoji      bool
	EmojiAssetsDir string
}

// S3Config is read only when StorageBackend is "s3".
type S3Config struct {
	Bucket          string
	Region          string
	Endpoint        string // empty = AWS; set for MinIO / R2 / B2 / Ceph
	Prefix          string // optional key prefix inside the bucket
	AccessKeyID     string
	SecretAccessKey string
	ForcePathStyle  bool // required by MinIO and most self-hosted services
}

// S3ReplicaConfig describes one replica in S3_REPLICAS_JSON when StorageBackend is "s3_replicated".
type S3ReplicaConfig struct {
	Name            string `json:"name"`
	Bucket          string `json:"bucket"`
	Region          string `json:"region"`
	Endpoint        string `json:"endpoint"`
	Prefix          string `json:"prefix"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	ForcePathStyle  bool   `json:"force_path_style"`
}

func Load() (*Config, error) {
	bodyMB := getEnvInt("HTTP_BODY_LIMIT_MB", 25)
	if bodyMB < 1 {
		bodyMB = 25
	}
	cfg := &Config{
		Port:               getEnvString("PORT", "4010"),
		DataDir:            getEnvString("DATA_DIR", "./data"),
		UploadSecret:       strings.TrimSpace(os.Getenv("UPLOAD_SECRET")),
		BodyLimitBytes:     bodyMB * 1024 * 1024,
		CORSOrigins:        getEnvArray("CORS_ORIGINS", nil),
		CacheControlMaxAge: getEnvInt("CACHE_CONTROL_MAX_AGE", 86400),
		StorageBackend:     strings.ToLower(getEnvString("STORAGE_BACKEND", "fs")),
		SeedEmoji:          getEnvBool("SEED_EMOJI", true),
		EmojiAssetsDir:     getEnvString("EMOJI_ASSETS_DIR", "./emoji"),
		S3: S3Config{
			Bucket:          getEnvString("S3_BUCKET", ""),
			Region:          getEnvString("S3_REGION", "us-east-1"),
			Endpoint:        getEnvString("S3_ENDPOINT", ""),
			Prefix:          getEnvString("S3_PREFIX", ""),
			AccessKeyID:     getEnvString("S3_ACCESS_KEY_ID", ""),
			SecretAccessKey: getEnvString("S3_SECRET_ACCESS_KEY", ""),
			ForcePathStyle:  getEnvBool("S3_FORCE_PATH_STYLE", false),
		},
		S3WriteQuorum:  getEnvInt("S3_WRITE_QUORUM", 0),
		S3LocalReplica: getEnvString("S3_LOCAL_REPLICA", ""),
	}
	switch cfg.StorageBackend {
	case "fs":
	case "s3":
		if cfg.S3.Bucket == "" {
			return nil, errors.New("STORAGE_BACKEND=s3 requires S3_BUCKET")
		}
	case "s3_replicated":
		raw := strings.TrimSpace(os.Getenv("S3_REPLICAS_JSON"))
		if raw == "" {
			return nil, errors.New("STORAGE_BACKEND=s3_replicated requires S3_REPLICAS_JSON")
		}
		var parsed []S3ReplicaConfig
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return nil, fmt.Errorf("S3_REPLICAS_JSON: %w", err)
		}
		if len(parsed) < 2 {
			return nil, errors.New("STORAGE_BACKEND=s3_replicated requires at least 2 replicas in S3_REPLICAS_JSON")
		}
		for i := range parsed {
			parsed[i].Name = strings.TrimSpace(parsed[i].Name)
			parsed[i].Bucket = strings.TrimSpace(parsed[i].Bucket)
			parsed[i].Region = strings.TrimSpace(parsed[i].Region)
			if parsed[i].Region == "" {
				parsed[i].Region = "us-east-1"
			}
			parsed[i].Endpoint = strings.TrimSpace(parsed[i].Endpoint)
			parsed[i].Prefix = strings.TrimSpace(parsed[i].Prefix)
			parsed[i].AccessKeyID = strings.TrimSpace(parsed[i].AccessKeyID)
			parsed[i].SecretAccessKey = strings.TrimSpace(parsed[i].SecretAccessKey)
			if parsed[i].Name == "" || parsed[i].Bucket == "" {
				return nil, fmt.Errorf("S3_REPLICAS_JSON[%d] requires name and bucket", i)
			}
		}
		if cfg.S3WriteQuorum != 0 && (cfg.S3WriteQuorum <= len(parsed)/2 || cfg.S3WriteQuorum > len(parsed)) {
			return nil, fmt.Errorf("S3_WRITE_QUORUM=%d must be a strict majority of %d replicas", cfg.S3WriteQuorum, len(parsed))
		}
		cfg.S3Replicas = parsed
	default:
		return nil, errors.New("STORAGE_BACKEND must be fs, s3, or s3_replicated, got " + cfg.StorageBackend)
	}
	if cfg.Port == "" {
		return nil, errors.New("PORT is empty")
	}
	if _, err := strconv.Atoi(cfg.Port); err != nil {
		return nil, errors.New("PORT must be numeric")
	}
	if cfg.CacheControlMaxAge < 0 {
		cfg.CacheControlMaxAge = 0
	}
	return cfg, nil
}

func getEnvString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func getEnvArray(key string, def []string) []string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}

func getEnvBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}
