package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

type S3Destination struct{}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func (S3Destination) Label() string { return "S3-compatible storage" }

func (S3Destination) Test(ctx context.Context, cfg ScheduleConfig) error {
	_, err := s3ListPage(ctx, cfg, normalizePrefix(cfg.S3.Prefix), "", 1)
	return err
}

func (S3Destination) Upload(ctx context.Context, cfg ScheduleConfig, filePath, filename string, size int64) error {
	key := normalizePrefix(cfg.S3.Prefix) + filename
	target, err := s3ObjectURL(cfg, key)
	if err != nil {
		return err
	}
	payloadHash, err := hashFileSHA256(filePath)
	if err != nil {
		return fmt.Errorf("hash backup archive: %w", err)
	}
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open backup archive: %w", err)
	}
	defer file.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, file)
	if err != nil {
		return fmt.Errorf("build S3 upload request: %w", err)
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	signS3Request(req, cfg.S3, payloadHash, time.Now().UTC())
	resp, body, err := doS3Request(req)
	if err != nil {
		return fmt.Errorf("S3 upload failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3ResponseError(resp, body, "S3 upload failed")
	}
	return nil
}

func (S3Destination) Prune(ctx context.Context, cfg ScheduleConfig, retention int) (int, error) {
	prefix := normalizePrefix(cfg.S3.Prefix)
	keys, err := s3ListAll(ctx, cfg, prefix)
	if err != nil {
		return 0, err
	}
	var backups []string
	for _, key := range keys {
		if isBackupFilename(filenameFromKey(key)) {
			backups = append(backups, key)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(backups)))
	keep := retention
	if keep < 1 {
		keep = 1
	}
	if len(backups) <= keep {
		return 0, nil
	}
	deleted := 0
	for _, key := range backups[keep:] {
		target, err := s3ObjectURL(cfg, key)
		if err != nil {
			return deleted, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
		if err != nil {
			return deleted, fmt.Errorf("build S3 delete request: %w", err)
		}
		signS3Request(req, cfg.S3, emptySHA256, time.Now().UTC())
		resp, body, err := doS3Request(req)
		if err != nil {
			return deleted, fmt.Errorf("S3 delete failed for %s: %w", key, err)
		}
		if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
			deleted++
			continue
		}
		return deleted, s3ResponseError(resp, body, fmt.Sprintf("S3 delete failed for %s", key))
	}
	return deleted, nil
}

type s3ListResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key string `xml:"Key"`
	} `xml:"Contents"`
}

func s3ListPage(ctx context.Context, cfg ScheduleConfig, prefix, continuationToken string, maxKeys int) (s3ListResult, error) {
	var result s3ListResult
	pairs := [][2]string{
		{"list-type", "2"},
		{"prefix", prefix},
	}
	if maxKeys > 0 {
		pairs = append(pairs, [2]string{"max-keys", fmt.Sprintf("%d", maxKeys)})
	}
	if continuationToken != "" {
		pairs = append(pairs, [2]string{"continuation-token", continuationToken})
	}
	base, err := s3BucketBase(cfg)
	if err != nil {
		return result, err
	}
	target := base + "?" + canonicalQuery(pairs)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return result, fmt.Errorf("build S3 list request: %w", err)
	}
	signS3Request(req, cfg.S3, emptySHA256, time.Now().UTC())
	resp, body, err := doS3Request(req)
	if err != nil {
		return result, fmt.Errorf("S3 list failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return result, s3ResponseError(resp, body, "S3 list failed")
	}
	if err := xml.Unmarshal(body, &result); err != nil {
		return result, fmt.Errorf("parse S3 list response: %w", err)
	}
	return result, nil
}

func s3ListAll(ctx context.Context, cfg ScheduleConfig, prefix string) ([]string, error) {
	var keys []string
	token := ""
	for {
		page, err := s3ListPage(ctx, cfg, prefix, token, 1000)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Contents {
			keys = append(keys, item.Key)
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return keys, nil
		}
		token = page.NextContinuationToken
	}
}

func s3BucketBase(cfg ScheduleConfig) (string, error) {
	endpoint, err := secureURL(cfg.S3.Endpoint, "S3 endpoint")
	if err != nil {
		return "", err
	}
	basePath := strings.TrimRight(endpoint.EscapedPath(), "/")
	return endpoint.Scheme + "://" + endpoint.Host + basePath + "/" + uriEncode(cfg.S3.Bucket), nil
}

func s3ObjectURL(cfg ScheduleConfig, key string) (string, error) {
	base, err := s3BucketBase(cfg)
	if err != nil {
		return "", err
	}
	segments := strings.Split(strings.TrimLeft(key, "/"), "/")
	for i, segment := range segments {
		segments[i] = uriEncode(segment)
	}
	return base + "/" + strings.Join(segments, "/"), nil
}

func hashFileSHA256(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func doS3Request(req *http.Request) (*http.Response, []byte, error) {
	resp, err := destinationHTTPClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp, nil, err
	}
	return resp, body, nil
}

func s3ResponseError(resp *http.Response, body []byte, context string) error {
	var parsed struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	_ = xml.Unmarshal(body, &parsed)
	detail := parsed.Message
	if detail == "" {
		detail = parsed.Code
	}
	if detail == "" {
		detail = strings.TrimSpace(string(body))
	}
	if len(detail) > 300 {
		detail = detail[:300]
	}
	if detail == "" {
		detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("%s: %s (HTTP %d)", context, detail, resp.StatusCode)
}

func signS3Request(req *http.Request, cfg S3Config, payloadHash string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "auto"
	}
	service := "s3"

	signed := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if contentType := req.Header.Get("Content-Type"); contentType != "" {
		signed["content-type"] = strings.Join(strings.Fields(contentType), " ")
	}
	keys := make([]string, 0, len(signed))
	for key := range signed {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var canonicalHeaders strings.Builder
	for _, key := range keys {
		canonicalHeaders.WriteString(key)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.TrimSpace(signed[key]))
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	uri := req.URL.EscapedPath()
	if uri == "" {
		uri = "/"
	}
	rawQuery := req.URL.RawQuery
	if rawQuery != "" {
		parts := strings.Split(rawQuery, "&")
		sort.Strings(parts)
		rawQuery = strings.Join(parts, "&")
	}

	canonicalRequest := strings.Join([]string{
		req.Method,
		uri,
		rawQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	canonicalHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(canonicalHash[:]),
	}, "\n")

	signingKey := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+cfg.SecretAccessKey), dateStamp), region), service), "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))

	req.Host = req.URL.Host
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cfg.AccessKeyID, scope, signedHeaders, signature,
	))
}

func hmacSHA256(key []byte, value string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(value))
	return mac.Sum(nil)
}

func canonicalQuery(pairs [][2]string) string {
	encoded := make([][2]string, 0, len(pairs))
	for _, pair := range pairs {
		encoded = append(encoded, [2]string{uriEncode(pair[0]), uriEncode(pair[1])})
	}
	sort.Slice(encoded, func(i, j int) bool {
		if encoded[i][0] == encoded[j][0] {
			return encoded[i][1] < encoded[j][1]
		}
		return encoded[i][0] < encoded[j][0]
	})
	parts := make([]string, 0, len(encoded))
	for _, pair := range encoded {
		parts = append(parts, pair[0]+"="+pair[1])
	}
	return strings.Join(parts, "&")
}

func uriEncode(value string) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
