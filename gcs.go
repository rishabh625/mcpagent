package main

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"cloud.google.com/go/storage"
)

type GCSUploader struct {
	client *storage.Client
}

func NewGCSUploader(ctx context.Context) (*GCSUploader, error) {
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("create storage client: %w", err)
	}
	return &GCSUploader{
		client: client,
	}, nil
}

func (u *GCSUploader) Close() error {
	return u.client.Close()
}

func (u *GCSUploader) UploadBytes(ctx context.Context, bucket string, objectPrefix string, objectBaseName string, contentType string, b []byte) (string, error) {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return "", fmt.Errorf("bucket is required")
	}

	objectBaseName = strings.TrimSpace(objectBaseName)
	if objectBaseName == "" {
		objectBaseName = "document"
	}
	objectBaseName = strings.ReplaceAll(objectBaseName, "..", "")
	objectName := path.Join(strings.Trim(objectPrefix, "/"), time.Now().UTC().Format("20060102T150405Z"), objectBaseName)

	obj := u.client.Bucket(bucket).Object(objectName)
	w := obj.NewWriter(ctx)
	if contentType != "" {
		w.ContentType = contentType
	}
	if _, err := w.Write(b); err != nil {
		_ = w.Close()
		return "", fmt.Errorf("write gcs object: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("close gcs writer: %w", err)
	}
	return fmt.Sprintf("gs://%s/%s", bucket, objectName), nil
}
