package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSeaweedFSStorage_Unit_Operations(t *testing.T) {
	const bucket = "amjil-storage"
	var (
		mu      sync.Mutex
		objects = make(map[string][]byte)
		healthy = true
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 校验 Path Style 路径格式：/{bucket} 或 /{bucket}/{key}
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		parts := strings.SplitN(trimmed, "/", 2)
		if len(parts) == 0 || parts[0] != bucket {
			http.NotFound(w, r)
			return
		}

		// HeadBucket (Ping)
		if len(parts) == 1 || parts[1] == "" {
			if r.Method == http.MethodHead {
				mu.Lock()
				ok := healthy
				mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		key := parts[1]
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			objects[key] = data
			mu.Unlock()
			w.Header().Set("ETag", `"mock-etag"`)
			w.WriteHeader(http.StatusOK)

		case http.MethodGet:
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)

		case http.MethodHead:
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)

		case http.MethodDelete:
			mu.Lock()
			_, existed := objects[key]
			delete(objects, key)
			mu.Unlock()
			if !existed {
				// 模拟某些 S3 兼容服务对不存在对象返回 404
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	store := NewSeaweedFSStorage(SeaweedFSConfig{
		Endpoint:              srv.URL,
		Region:                "us-east-1",
		Bucket:                bucket,
		AccessKey:             "test-access",
		SecretKey:             "test-secret",
		UsePathStyle:          true,
		ChecksumWhenRequired:  true,
		ConnectTimeout:        2 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	})

	ctx := context.Background()
	key := "xamt/files/2026/12/08/unit-test-obj"
	payload := []byte("hello seaweedfs s3")

	if err := store.Ping(ctx); err != nil {
		t.Fatalf("ping failed: %v", err)
	}

	if err := store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "text/plain"); err != nil {
		t.Fatalf("put failed: %v", err)
	}

	exists, err := store.Exists(ctx, key)
	if err != nil || !exists {
		t.Fatalf("want exists=true, got exists=%v err=%v", exists, err)
	}

	rc, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("want %q, got %q", payload, got)
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("first delete failed: %v", err)
	}
	// 重复删除不存在的对象必须幂等成功
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("idempotent delete failed: %v", err)
	}

	exists, err = store.Exists(ctx, key)
	if err != nil || exists {
		t.Fatalf("want exists=false after delete, got exists=%v err=%v", exists, err)
	}

	if _, err := store.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	// 模拟后端返回 503
	mu.Lock()
	healthy = false
	mu.Unlock()
	if err := store.Ping(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable on 503, got %v", err)
	}
}

func TestSeaweedFSStorage_Unit_Unreachable(t *testing.T) {
	srv := httptest.NewServer(http.NewServeMux())
	closedURL := srv.URL
	srv.Close()

	store := NewSeaweedFSStorage(SeaweedFSConfig{
		Endpoint:              closedURL,
		Region:                "us-east-1",
		Bucket:                "amjil-storage",
		AccessKey:             "test",
		SecretKey:             "test",
		UsePathStyle:          true,
		ConnectTimeout:        500 * time.Millisecond,
		ResponseHeaderTimeout: 500 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := store.Ping(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable when endpoint unreachable, got %v", err)
	}
}

// TestSeaweedFSStorage_Integration 实机连接 SeaweedFS 验证上传、下载、删除与校验和兼容性。
// 运行方式：
//
//	SEAWEEDFS_INTEGRATION_TEST=1 \
//	S3_ENDPOINT=http://100.64.0.8:8333 \
//	S3_BUCKET=amjil-storage \
//	S3_ACCESS_KEY=... \
//	S3_SECRET_KEY=... \
//	go test -v ./internal/storage -run TestSeaweedFSStorage_Integration
func TestSeaweedFSStorage_Integration(t *testing.T) {
	if os.Getenv("SEAWEEDFS_INTEGRATION_TEST") != "1" {
		t.Skip("set SEAWEEDFS_INTEGRATION_TEST=1 to run live SeaweedFS S3 test")
	}

	endpoint := envOrDefault("S3_ENDPOINT", "http://100.64.0.8:8333")
	bucket := envOrDefault("S3_BUCKET", "amjil-storage")
	accessKey := os.Getenv("S3_ACCESS_KEY")
	secretKey := os.Getenv("S3_SECRET_KEY")
	if accessKey == "" || secretKey == "" {
		t.Fatal("S3_ACCESS_KEY and S3_SECRET_KEY must be set for integration test")
	}

	checksumWhenRequired, _ := strconv.ParseBool(os.Getenv("S3_CHECKSUM_WHEN_REQUIRED"))

	store := NewSeaweedFSStorage(SeaweedFSConfig{
		Endpoint:              endpoint,
		Region:                envOrDefault("S3_REGION", "us-east-1"),
		Bucket:                bucket,
		AccessKey:             accessKey,
		SecretKey:             secretKey,
		UsePathStyle:          true,
		ChecksumWhenRequired:  checksumWhenRequired,
		ConnectTimeout:        5 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := store.Ping(ctx); err != nil {
		t.Fatalf("Ping(%s/%s) failed: %v", endpoint, bucket, err)
	}

	// 构造 2MB 随机内容验证已知长度流式上传和校验和兼容性
	payload := make([]byte, 2<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("generate payload: %v", err)
	}
	wantHash := sha256.Sum256(payload)

	key := fmt.Sprintf("_smoke_test/%s/%s.bin", time.Now().UTC().Format("2006/01/02"), uuid.NewString())
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_ = store.Delete(cleanCtx, key)
	})

	if err := store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "application/octet-stream"); err != nil {
		t.Fatalf("Put failed (if SeaweedFS rejects SDK default checksum, retry with S3_CHECKSUM_WHEN_REQUIRED=true): %v", err)
	}

	exists, err := store.Exists(ctx, key)
	if err != nil || !exists {
		t.Fatalf("Exists after Put: got exists=%v err=%v", exists, err)
	}

	rc, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, rc)
	_ = rc.Close()
	if copyErr != nil {
		t.Fatalf("read object body failed: %v", copyErr)
	}
	if n != int64(len(payload)) {
		t.Fatalf("downloaded size mismatch: want %d, got %d", len(payload), n)
	}
	if !bytes.Equal(h.Sum(nil), wantHash[:]) {
		t.Fatalf("downloaded sha256 mismatch")
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("second idempotent Delete failed: %v", err)
	}

	exists, err = store.Exists(ctx, key)
	if err != nil || exists {
		t.Fatalf("Exists after Delete: want false, got exists=%v err=%v", exists, err)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
