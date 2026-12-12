package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type objectStamp struct {
	Size int64  `json:"size"`
	Tag  string `json:"tag,omitempty"`
	Time int64  `json:"mtime,omitempty"`
}

type storage interface {
	Inventory(context.Context, []string) (map[string]objectStamp, error)
	Put(context.Context, string, *os.File, int64) (objectStamp, error)
	Open(context.Context, string) (io.ReadCloser, error)
	Close() error
}

func openStorage(ctx context.Context, cfg storageConfig, write bool) (storage, error) {
	if cfg.Type == "local" {
		if write {
			if err := os.MkdirAll(cfg.Folder, 0755); err != nil {
				return nil, err
			}
		}
		root, err := os.OpenRoot(cfg.Folder)
		if !write && os.IsNotExist(err) {
			return &localStorage{}, nil
		}
		if err != nil {
			return nil, err
		}
		return &localStorage{root}, nil
	}
	var options []func(*awsconfig.LoadOptions) error
	region := cfg.Region
	if region == "" {
		region = os.Getenv("S3_REGION")
	}
	if region != "" {
		options = append(options, awsconfig.WithRegion(region))
	}
	if cfg.Profile != "" {
		options = append(options, awsconfig.WithSharedConfigProfile(cfg.Profile))
	}
	key := os.Getenv("S3_ACCESS_KEY_ID")
	secret := os.Getenv("S3_SECRET_ACCESS_KEY")
	token := os.Getenv("S3_SESSION_TOKEN")
	if key != "" || secret != "" || token != "" {
		if key == "" || secret == "" {
			return nil, fmt.Errorf("set both S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY")
		}
		options = append(options, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(key, secret, token)))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return nil, err
	}
	if awsCfg.Region == "" {
		return nil, fmt.Errorf("set storage.region or S3_REGION")
	}
	api := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
			o.UsePathStyle = true
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
	})
	uploader := transfermanager.New(api, func(o *transfermanager.Options) {
		o.Concurrency = 2
		o.PartSizeBytes = 16 << 20
		o.MultipartUploadThreshold = 32 << 20
		o.FailTimeout = 5 * time.Second
		if cfg.Endpoint != "" {
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		}
	})
	return &s3Storage{api: api, uploader: uploader, bucket: cfg.Bucket, prefix: cfg.Prefix}, nil
}

type localStorage struct{ root *os.Root }

func (s *localStorage) Close() error {
	if s.root == nil {
		return nil
	}
	return s.root.Close()
}

func (s *localStorage) Inventory(ctx context.Context, keys []string) (map[string]objectStamp, error) {
	result := make(map[string]objectStamp, len(keys))
	if s.root == nil {
		return result, nil
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := s.root.Lstat(filepath.FromSlash(key))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			result[key] = localStamp(info)
		}
	}
	return result, nil
}

func localStamp(info fs.FileInfo) objectStamp {
	return objectStamp{Size: info.Size(), Time: info.ModTime().UnixNano()}
}

func (s *localStorage) Put(ctx context.Context, key string, file *os.File, size int64) (objectStamp, error) {
	name := filepath.FromSlash(key)
	if !filepath.IsLocal(name) {
		return objectStamp{}, fmt.Errorf("invalid local path %q", key)
	}
	if err := s.root.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return objectStamp{}, err
	}
	tmp := filepath.Join(filepath.Dir(name), ".losa-"+rand.Text())
	out, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return objectStamp{}, err
	}
	defer s.root.Remove(tmp)
	n, copyErr := io.Copy(out, contextReader{ctx, file})
	if copyErr == nil {
		copyErr = out.Sync()
	}
	closeErr := out.Close()
	if copyErr != nil {
		return objectStamp{}, copyErr
	}
	if closeErr != nil {
		return objectStamp{}, closeErr
	}
	if n != size {
		return objectStamp{}, fmt.Errorf("copied %d bytes, expected %d", n, size)
	}
	if err := ctx.Err(); err != nil {
		return objectStamp{}, err
	}
	if err := s.root.Rename(tmp, name); err != nil {
		return objectStamp{}, err
	}
	info, err := s.root.Lstat(name)
	if err != nil {
		return objectStamp{}, err
	}
	return localStamp(info), nil
}

func (s *localStorage) Open(_ context.Context, key string) (io.ReadCloser, error) {
	if s.root == nil {
		return nil, os.ErrNotExist
	}
	f, err := s.root.Open(filepath.FromSlash(key))
	if err != nil {
		return nil, err
	}
	return f, nil
}

type s3Storage struct {
	api      *s3.Client
	uploader *transfermanager.Client
	bucket   string
	prefix   string
}

func (s *s3Storage) Close() error { return nil }

func (s *s3Storage) Inventory(ctx context.Context, keys []string) (map[string]objectStamp, error) {
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	result := make(map[string]objectStamp, len(keys))
	if len(keys) == 0 {
		return result, nil
	}
	prefix := ""
	if s.prefix != "" {
		prefix = s.prefix + "/"
	}
	pages := s3.NewListObjectsV2Paginator(s.api, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucket), Prefix: aws.String(prefix),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Contents {
			key := strings.TrimPrefix(aws.ToString(item.Key), prefix)
			if wanted[key] && aws.ToString(item.ETag) != "" {
				result[key] = objectStamp{Size: aws.ToInt64(item.Size), Tag: strings.Trim(aws.ToString(item.ETag), `"`)}
			}
		}
	}
	return result, nil
}

func (s *s3Storage) Put(ctx context.Context, key string, file *os.File, size int64) (objectStamp, error) {
	result, err := s.uploader.UploadObject(ctx, &transfermanager.UploadObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(joinPrefix(s.prefix, key)), Body: file,
	})
	if err != nil {
		return objectStamp{}, err
	}
	tag := strings.Trim(aws.ToString(result.ETag), `"`)
	if tag == "" {
		return objectStamp{}, fmt.Errorf("S3 upload response is missing an ETag")
	}
	return objectStamp{Size: size, Tag: tag}, nil
}

func (s *s3Storage) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	result, err := s.api.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(joinPrefix(s.prefix, key)),
	})
	if err != nil {
		return nil, err
	}
	return result.Body, nil
}
