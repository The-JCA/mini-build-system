package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func restoreFromS3(
	ctx context.Context,
	client *s3.Client,
	bucket, fingerprint, outputPath string,
) (checksum string, restored bool, err error) {
	obj, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(fingerprint),
	})
	if err == nil {
		defer obj.Body.Close()
		data, err := io.ReadAll(obj.Body)
		if err != nil {
			return "", false, fmt.Errorf("read S3 object %q: %w", fingerprint, err)
		}

		permissionBits := obj.Metadata["permission-bits"]
		mode, err := strconv.ParseUint(permissionBits, 8, 9)
		if err != nil {
			return "", false, fmt.Errorf("invalid permission bits %q: %w", permissionBits, err)
		}

		expected, ok := obj.Metadata["output-checksum"]
		actual := fmt.Sprintf("%x", sha256.Sum256(data))
		verified := ok && actual == expected

		if verified {
			tmpDir, err := os.MkdirTemp(filepath.Dir(outputPath), ".output-*")
			if err != nil {
				return "", false, fmt.Errorf("create temporary %q output file: %w", outputPath, err)
			}
			path := filepath.Join(tmpDir, filepath.Base(outputPath))
			defer os.RemoveAll(tmpDir)

			if err := os.WriteFile(path, data, 0600); err != nil {
				return "", false, fmt.Errorf("s3 download write fail: %v", err)
			}
			if err := os.Chmod(path, os.FileMode(mode)); err != nil {
				return "", false, fmt.Errorf("s3 download change mode fail: %v", err)
			}
			if err := os.Rename(path, outputPath); err != nil {
				return "", false, fmt.Errorf("replace %q output file: %w", outputPath, err)
			}
			return actual, true, nil
		} else {
			return "", false, fmt.Errorf("missing or mismatched checksum for S3 object %q", fingerprint)

		}
	}
	return "", false, err
}

func uploadToS3(
	ctx context.Context,
	client *s3.Client,
	bucket, fingerprint, outputPath, checksum string,
) error {
	original, err := os.ReadFile(outputPath)
	if err != nil {
		return fmt.Errorf("%s: %v", outputPath, err)
	}
	info, err := os.Stat(outputPath)
	if err != nil {
		return fmt.Errorf("stat %q: %w", outputPath, err)
	}
	permissionbits := fmt.Sprintf("%03o", info.Mode().Perm())
	body := bytes.NewReader(original)
	key := fingerprint
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   body,
		Metadata: map[string]string{
			"output-checksum": checksum,
			"permission-bits": permissionbits,
		},
	})

	if err != nil {
		return fmt.Errorf("write s3 obj: %w", err)
	}

	return nil
}
