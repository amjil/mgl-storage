package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type SeaweedFSConfig struct {
	Endpoint              string
	Region                string
	Bucket                string
	AccessKey             string
	SecretKey             string
	UsePathStyle          bool
	ChecksumWhenRequired  bool
	ConnectTimeout        time.Duration
	ResponseHeaderTimeout time.Duration
}

type SeaweedFSStorage struct {
	client *s3.Client
	bucket string
}

func NewSeaweedFSStorage(cfg SeaweedFSConfig) *SeaweedFSStorage {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   cfg.ConnectTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}

	awsCfg := aws.Config{
		Region: cfg.Region,
		Credentials: credentials.NewStaticCredentialsProvider(
			cfg.AccessKey,
			cfg.SecretKey,
			"",
		),
		HTTPClient: &http.Client{
			Transport: transport,
		},
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(cfg.Endpoint)
		o.UsePathStyle = cfg.UsePathStyle
		if cfg.ChecksumWhenRequired {
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		}
	})

	return &SeaweedFSStorage{
		client: client,
		bucket: cfg.Bucket,
	}
}

func (s *SeaweedFSStorage) Put(
	ctx context.Context,
	key string,
	body io.Reader,
	size int64,
	contentType string,
) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
		ContentType:   aws.String(contentType),
	})
	if err != nil {
		return mapStorageError("put", err)
	}
	return nil
}

func (s *SeaweedFSStorage) Get(
	ctx context.Context,
	key string,
) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFoundError(err) {
			return nil, ErrNotFound
		}
		return nil, mapStorageError("get", err)
	}
	return out.Body, nil
}

func (s *SeaweedFSStorage) Delete(
	ctx context.Context,
	key string,
) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return mapStorageError("delete", err)
	}
	return nil
}

func (s *SeaweedFSStorage) Exists(
	ctx context.Context,
	key string,
) (bool, error) {
	_, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFoundError(err) {
			return false, nil
		}
		return false, mapStorageError("exists", err)
	}
	return true, nil
}

func (s *SeaweedFSStorage) Ping(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(s.bucket),
	})
	if err != nil {
		return mapStorageError("ping", err)
	}
	return nil
}

func isNotFoundError(err error) bool {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchKey":
			return true
		}
	}
	return false
}

func mapStorageError(op string, err error) error {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		code := respErr.HTTPStatusCode()
		// status 0：连接拒绝/断连等未拿到有效 HTTP 响应
		if code == 0 || code >= 500 || code == http.StatusRequestTimeout {
			return fmt.Errorf("%w (%s): status %d", ErrUnavailable, op, code)
		}
		return fmt.Errorf("storage %s failed: status %d", op, code)
	}
	// 连接拒绝、Tailscale 断连、超时均归类为底层存储不可用
	return fmt.Errorf("%w (%s): %v", ErrUnavailable, op, err)
}
