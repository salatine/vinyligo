package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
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

	uploadMaxAttempts = 4
	uploadBaseBackoff = 500 * time.Millisecond

	verifyMaxAttempts = 6
	verifyBaseBackoff = 500 * time.Millisecond
	verifyTimeout     = 15 * time.Second
)

type PictureHandler struct {
	client    *s3.Client
	bucket    string
	publicURL string

	httpClient *http.Client

	// dedup em memória: caminho de arquivo já processado -> URL pública.
	mu       sync.Mutex
	uploaded map[string]string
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
		client:     client,
		bucket:     bucket,
		publicURL:  strings.TrimRight(publicURL, "/"),
		httpClient: &http.Client{Timeout: verifyTimeout},
		uploaded:   make(map[string]string),
	}, nil
}

func (h *PictureHandler) UploadPicture(picturePath string) (string, error) {
	// Dedup: o mesmo arquivo não é processado/enviado mais de uma vez.
	h.mu.Lock()
	if cached, ok := h.uploaded[picturePath]; ok {
		h.mu.Unlock()
		return cached, nil
	}
	h.mu.Unlock()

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

	data := buf.Bytes()

	// Validação: garante que o JPEG codificado é decodificável e não está vazio.
	if err := validateJPEG(data); err != nil {
		return "", fmt.Errorf("imagem codificada inválida (%s): %w", picturePath, err)
	}

	// Key derivada do conteúdo: uploads idênticos são idempotentes (mesmo objeto).
	sum := sha256.Sum256(data)
	key := fmt.Sprintf("products/%s.jpg", hex.EncodeToString(sum[:]))

	contentType := "image/jpeg"

	if err := h.putObjectWithRetry(key, data, contentType); err != nil {
		return "", err
	}

	imageURL := fmt.Sprintf("%s/%s", h.publicURL, key)

	// Garante que a URL pública está de fato acessível antes de entregá-la
	// ao ML/Shopify, evitando imagens faltando por propagação/consistência.
	if err := h.verifyPublicURL(imageURL); err != nil {
		return "", fmt.Errorf("url pública não acessível para %s: %w", picturePath, err)
	}

	h.mu.Lock()
	h.uploaded[picturePath] = imageURL
	h.mu.Unlock()

	return imageURL, nil
}

func validateJPEG(data []byte) error {
	if len(data) == 0 {
		return errors.New("conteúdo vazio")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("falha ao decodificar: %w", err)
	}
	if cfg.Width == 0 || cfg.Height == 0 {
		return errors.New("dimensões inválidas")
	}
	return nil
}

func (h *PictureHandler) putObjectWithRetry(key string, data []byte, contentType string) error {
	var lastErr error
	for attempt := 1; attempt <= uploadMaxAttempts; attempt++ {
		_, err := h.client.PutObject(
			context.Background(),
			&s3.PutObjectInput{
				Bucket:        aws.String(h.bucket),
				Key:           aws.String(key),
				Body:          bytes.NewReader(data),
				ContentType:   aws.String(contentType),
				ContentLength: aws.Int64(int64(len(data))),
			},
		)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt < uploadMaxAttempts {
			time.Sleep(backoff(uploadBaseBackoff, attempt))
		}
	}
	return fmt.Errorf("failed to upload image to R2 after %d attempts: %w", uploadMaxAttempts, lastErr)
}

// verifyPublicURL confirma via HTTP que o objeto está acessível publicamente.
func (h *PictureHandler) verifyPublicURL(imageURL string) error {
	var lastErr error
	for attempt := 1; attempt <= verifyMaxAttempts; attempt++ {
		ok, err := h.checkURL(imageURL)
		if ok {
			return nil
		}
		lastErr = err
		if attempt < verifyMaxAttempts {
			time.Sleep(backoff(verifyBaseBackoff, attempt))
		}
	}
	if lastErr == nil {
		lastErr = errors.New("status não-OK")
	}
	return lastErr
}

func (h *PictureHandler) checkURL(imageURL string) (bool, error) {
	req, err := http.NewRequest(http.MethodHead, imageURL, nil)
	if err != nil {
		return false, err
	}
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, nil
	}
	return false, fmt.Errorf("status %d ao acessar %s", resp.StatusCode, imageURL)
}

func backoff(base time.Duration, attempt int) time.Duration {
	// backoff exponencial: base * 2^(attempt-1)
	return base * time.Duration(1<<uint(attempt-1))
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
