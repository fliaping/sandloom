package blobstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fliaping/sandloom/internal/config"
)

// ErrNotFound signals that the requested object key does not exist (bucket exists).
var ErrNotFound = os.ErrNotExist

// UnavailableError maps to HTTP 503 OBJECT_STORE_UNAVAILABLE.
type UnavailableError struct {
	Detail string
}

func (e *UnavailableError) Error() string { return "OBJECT_STORE_UNAVAILABLE" }

// ObjectStore is the minimal object storage interface used by templates and dormant snapshots.
type ObjectStore interface {
	EnsureBucket(ctx context.Context) error
	UploadFile(ctx context.Context, key, path string) (string, error)
	DownloadTo(ctx context.Context, keyOrURI, destination string) error
	Delete(ctx context.Context, keyOrURI string) error
}

// S3Store is a lightweight, zero-bloat AWS SigV4 path-style S3 client compatible with AWS S3, MinIO, R2, etc.
type S3Store struct {
	endpoint   string
	bucket     string
	basePrefix string
	region     string
	accessKey  string
	secretKey  string
	httpClient *http.Client
}

// New creates an ObjectStore from Settings, or returns (nil, nil) when disabled / unconfigured.
func New(settings *config.Settings) (ObjectStore, error) {
	switch settings.ObjectStoreBackend {
	case "disabled":
		return nil, nil
	case "s3":
		if strings.TrimSpace(settings.BlobStoreBucket) == "" {
			return nil, nil
		}
		ak := os.Getenv("BLOBSTORE_ACCESS_KEY")
		sk := os.Getenv("BLOBSTORE_SECRET_KEY")
		if (ak == "") != (sk == "") {
			return nil, errors.New("BlobStore access key and secret key must be set together or not at all")
		}
		if ak == "" {
			ak = os.Getenv("AWS_ACCESS_KEY_ID")
			sk = os.Getenv("AWS_SECRET_ACCESS_KEY")
		}
		endpoint := strings.TrimRight(strings.TrimSpace(settings.BlobStoreEndpoint), "/")
		region := strings.TrimSpace(settings.BlobStoreRegion)
		if region == "" {
			region = "us-east-1"
		}
		if endpoint == "" {
			endpoint = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
		}
		return &S3Store{
			endpoint:   endpoint,
			bucket:     strings.TrimSpace(settings.BlobStoreBucket),
			basePrefix: config.NormalizePrefix(settings.BlobStoreBasePrefix),
			region:     region,
			accessKey:  ak,
			secretKey:  sk,
			httpClient: &http.Client{Timeout: 5 * time.Minute},
		}, nil
	default:
		return nil, fmt.Errorf("plugin %q in 'agent_sandbox.object_stores' is not installed", settings.ObjectStoreBackend)
	}
}

func (s *S3Store) URI(key string) (string, error) {
	norm := strings.TrimLeft(key, "/")
	if norm == "" {
		return "", errors.New("BlobStore key must not be empty")
	}
	return "blob://" + norm, nil
}

func (s *S3Store) FullKey(keyOrURI string) (string, error) {
	rel := keyOrURI
	if strings.HasPrefix(keyOrURI, "blob://") {
		u, err := url.Parse(keyOrURI)
		if err != nil || u.Scheme != "blob" {
			return "", fmt.Errorf("not a blob:// URI: %q", keyOrURI)
		}
		rel = strings.TrimLeft(u.Host+u.Path, "/")
		if rel == "" {
			return "", errors.New("blob:// URI is missing an object key")
		}
	}
	rel = strings.TrimLeft(rel, "/")
	if rel == "" {
		return "", errors.New("BlobStore key must not be empty")
	}
	if s.basePrefix != "" && strings.HasPrefix(rel, s.basePrefix) {
		return rel, nil
	}
	return s.basePrefix + rel, nil
}

func (s *S3Store) objectURL(fullKey string) string {
	parts := strings.Split(fullKey, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("%s/%s/%s", s.endpoint, url.PathEscape(s.bucket), strings.Join(parts, "/"))
}

func (s *S3Store) bucketURL() string {
	return fmt.Sprintf("%s/%s", s.endpoint, url.PathEscape(s.bucket))
}

func (s *S3Store) sign(req *http.Request, payloadHash string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if s.accessKey == "" || s.secretKey == "" {
		return
	}

	headers := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var canonHeaders strings.Builder
	for _, k := range keys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.TrimSpace(headers[k]))
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonURI := req.URL.EscapedPath()
	if canonURI == "" {
		canonURI = "/"
	}
	canonQuery := req.URL.Query().Encode()
	canonReq := strings.Join([]string{
		req.Method,
		canonURI,
		canonQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	sum := sha256.Sum256([]byte(canonReq))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s", amzDate, scope, hex.EncodeToString(sum[:]))

	kDate := hmacSHA256([]byte("AWS4"+s.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, s.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.accessKey, scope, signedHeaders, sig)
	req.Header.Set("Authorization", auth)
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

type s3ErrorXML struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (s *S3Store) doWithRetry(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(100<<attempt) * time.Millisecond):
			}
		}
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		resp, err := s.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 500 || resp.StatusCode == 429 {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("http %d", resp.StatusCode)
			continue
		}
		return resp, nil
	}
	return nil, &UnavailableError{Detail: fmt.Sprintf("%s@%s: %v", s.bucket, s.endpoint, lastErr)}
}

func (s *S3Store) EnsureBucket(ctx context.Context) error {
	emptyHash := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	resp, err := s.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.bucketURL(), nil)
		if err != nil {
			return nil, err
		}
		s.sign(req, emptyHash, time.Now())
		return req, nil
	})
	if err != nil {
		return nil // non-fatal at startup
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode != 404 {
		return nil
	}
	var body []byte
	if s.region != "" && s.region != "us-east-1" {
		body = []byte(fmt.Sprintf(`<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>%s</LocationConstraint></CreateBucketConfiguration>`, s.region))
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	resp2, err := s.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.bucketURL(), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.ContentLength = int64(len(body))
		s.sign(req, payloadHash, time.Now())
		return req, nil
	})
	if err == nil && resp2 != nil {
		_ = resp2.Body.Close()
	}
	return nil
}

func (s *S3Store) UploadFile(ctx context.Context, key, path string) (string, error) {
	fk, err := s.FullKey(key)
	if err != nil {
		return "", err
	}
	// Compute SHA256 for SigV4
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()
		return "", err
	}
	_ = f.Close()
	payloadHash := hex.EncodeToString(h.Sum(nil))

	resp, err := s.doWithRetry(ctx, func() (*http.Request, error) {
		stream, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.objectURL(fk), stream)
		if err != nil {
			_ = stream.Close()
			return nil, err
		}
		req.ContentLength = st.Size()
		s.sign(req, payloadHash, time.Now())
		return req, nil
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", &UnavailableError{Detail: fmt.Sprintf("PUT %s status %d", fk, resp.StatusCode)}
	}
	return s.URI(key)
}

func (s *S3Store) DownloadTo(ctx context.Context, keyOrURI, destination string) error {
	fk, err := s.FullKey(keyOrURI)
	if err != nil {
		return err
	}
	emptyHash := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	resp, err := s.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.objectURL(fk), nil)
		if err != nil {
			return nil, err
		}
		s.sign(req, emptyHash, time.Now())
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var xmlErr s3ErrorXML
		_ = xml.Unmarshal(body, &xmlErr)
		if xmlErr.Code == "NoSuchBucket" || strings.Contains(strings.ToLower(string(body)), "nosuchbucket") {
			return &UnavailableError{Detail: fmt.Sprintf("%s@%s: NoSuchBucket", s.bucket, s.endpoint)}
		}
		return ErrNotFound
	}
	if resp.StatusCode >= 300 {
		return &UnavailableError{Detail: fmt.Sprintf("GET %s status %d", fk, resp.StatusCode)}
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	out, err := os.Create(destination)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(destination)
		return copyErr
	}
	return closeErr
}

func (s *S3Store) Delete(ctx context.Context, keyOrURI string) error {
	fk, err := s.FullKey(keyOrURI)
	if err != nil {
		return err
	}
	emptyHash := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	resp, err := s.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.objectURL(fk), nil)
		if err != nil {
			return nil, err
		}
		s.sign(req, emptyHash, time.Now())
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != 404 {
		return &UnavailableError{Detail: fmt.Sprintf("DELETE %s status %d", fk, resp.StatusCode)}
	}
	return nil
}
