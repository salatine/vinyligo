package handlers

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/disintegration/imaging"
)

const (
	maxWidth    = 800
	jpegQuality = 50
)

type PictureHandler struct {
	client    *s3.Client
	bucket    string
	publicURL string
}

func NewPictureHandler(
	accountID string,
	accessKeyID string,
	secretAccessKey string,
	bucket string,
	publicURL string,
) (*PictureHandler, error) {

	cfg, err := config.LoadDefaultConfig(
		context.Background(),
		config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				accessKeyID,
				secretAccessKey,
				"",
			),
		),
		config.WithRegion("auto"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to load R2 config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(
			fmt.Sprintf(
				"https://%s.r2.cloudflarestorage.com",
				accountID,
			),
		)
	})

	return &PictureHandler{
		client:    client,
		bucket:    bucket,
		publicURL: strings.TrimRight(publicURL, "/"),
	}, nil
}

func (h *PictureHandler) UploadPicture(picturePath string) (string, error) {
	img, err := imaging.Open(picturePath, imaging.AutoOrientation(true))
	if err != nil {
		return "", fmt.Errorf("failed to open image: %w", err)
	}

	if img.Bounds().Dx() > maxWidth {
		img = imaging.Resize(img, maxWidth, 0, imaging.Box)
	}

	var buf bytes.Buffer

	if err := jpeg.Encode(
		&buf,
		img,
		&jpeg.Options{
			Quality: jpegQuality,
		},
	); err != nil {
		return "", fmt.Errorf("failed to encode image: %w", err)
	}

	key := fmt.Sprintf(
		"products/%d.jpg",
		time.Now().UnixNano(),
	)

	contentType := "image/jpeg"

	_, err = h.client.PutObject(
		context.Background(),
		&s3.PutObjectInput{
			Bucket:      aws.String(h.bucket),
			Key:         aws.String(key),
			Body:        bytes.NewReader(buf.Bytes()),
			ContentType: aws.String(contentType),
		},
	)
	if err != nil {
		return "", fmt.Errorf("failed to upload image to R2: %w", err)
	}

	imageURL := fmt.Sprintf(
		"%s/%s",
		h.publicURL,
		key,
	)

	return imageURL, nil
}

func (h *PictureHandler) DeletePicture(imageURL string) error {
	u, err := url.Parse(imageURL)
	if err != nil {
		return fmt.Errorf("failed to parse image URL: %w", err)
	}

	key := strings.TrimPrefix(
		path.Clean(u.Path),
		"/",
	)

	if key == "" {
		return fmt.Errorf("invalid image URL: empty object key")
	}

	_, err = h.client.DeleteObject(
		context.Background(),
		&s3.DeleteObjectInput{
			Bucket: aws.String(h.bucket),
			Key:    aws.String(key),
		},
	)
	if err != nil {
		return fmt.Errorf("failed to delete image from R2: %w", err)
	}

	return nil
}
