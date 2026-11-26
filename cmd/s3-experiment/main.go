package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func main() {
	ctx := context.Background()

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-2"))
	if err != nil {
		log.Fatalf("load AWS config: %v", err)
	}

	client := s3.NewFromConfig(cfg)
	bucket := os.Getenv("S3_BUCKET")
	if bucket == "" {
		log.Fatal("set S3_BUCKET to your full bucket name")
	}

	original, err := os.ReadFile("build/main.o")
	if err != nil {
		log.Fatalf("build/main.o: %v", err)
	}

	body := bytes.NewReader(original)
	key := "experiments/main.o"
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   body,
	})

	if err != nil {
		log.Fatalf("write s3 obj: %v", err)
	}

	obj, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		log.Fatalf("download S3 object: %v", err)
	}
	defer obj.Body.Close()

	data, err := io.ReadAll(obj.Body)
	if err != nil {
		log.Fatalf("read S3 object: %v", err)
	}

	if sha256.Sum256(data) != sha256.Sum256(original) {
		log.Fatalf("uploaded key doesnt match orignal\noriginal: %q\nuploaded: %q", original, data)
	}
	fmt.Printf("Verified S3 round trip for %s (SHA-256: %x)\n", key, sha256.Sum256(data))
}
