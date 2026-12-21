package backup

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
)

type WebDAVDestination struct{}

func (WebDAVDestination) Label() string { return "WebDAV" }

func (WebDAVDestination) Test(ctx context.Context, cfg ScheduleConfig) error {
	base, err := webdavFolderURL(cfg)
	if err != nil {
		return err
	}
	if err := ensureWebDAVFolder(ctx, cfg, base); err != nil {
		return err
	}
	body := []byte(`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:displayname/></d:prop></d:propfind>`)
	resp, respBody, err := doWebDAVRequest(ctx, "PROPFIND", base, davHeaders(cfg, "0"), bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return fmt.Errorf("WebDAV folder check failed: %w", err)
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return webdavResponseError(resp, respBody, "WebDAV folder check failed")
	}
	return nil
}

func (WebDAVDestination) Upload(ctx context.Context, cfg ScheduleConfig, filePath, filename string, size int64) error {
	base, err := webdavFolderURL(cfg)
	if err != nil {
		return err
	}
	if err := ensureWebDAVFolder(ctx, cfg, base); err != nil {
		return err
	}
	target := base + url.PathEscape(filename)
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open backup archive: %w", err)
	}
	defer file.Close()
	headers := map[string]string{
		"Authorization": davAuth(cfg),
		"Content-Type":  "application/octet-stream",
	}
	resp, respBody, err := doWebDAVRequest(ctx, http.MethodPut, target, headers, file, size)
	if err != nil {
		return fmt.Errorf("WebDAV upload failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return webdavResponseError(resp, respBody, "WebDAV upload failed")
	}
	return nil
}

func (WebDAVDestination) Prune(ctx context.Context, cfg ScheduleConfig, retention int) (int, error) {
	base, err := webdavFolderURL(cfg)
	if err != nil {
		return 0, err
	}
	if err := ensureWebDAVFolder(ctx, cfg, base); err != nil {
		return 0, err
	}
	body := []byte(`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:displayname/></d:prop></d:propfind>`)
	resp, respBody, err := doWebDAVRequest(ctx, "PROPFIND", base, davHeaders(cfg, "1"), bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return 0, fmt.Errorf("WebDAV list failed: %w", err)
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return 0, webdavResponseError(resp, respBody, "WebDAV list failed")
	}
	var listing struct {
		Responses []struct {
			Href string `xml:"href"`
		} `xml:"response"`
	}
	if err := xml.Unmarshal(respBody, &listing); err != nil {
		return 0, fmt.Errorf("parse WebDAV list response: %w", err)
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return 0, err
	}
	type entry struct {
		name string
		href string
	}
	var entries []entry
	for _, item := range listing.Responses {
		href := strings.TrimSpace(item.Href)
		if href == "" {
			continue
		}
		resolved, err := baseURL.Parse(href)
		if err != nil {
			continue
		}
		if strings.HasSuffix(resolved.Path, "/") {
			continue
		}
		name := resolved.Path[strings.LastIndex(resolved.Path, "/")+1:]
		if isBackupFilename(name) {
			entries = append(entries, entry{name: name, href: resolved.String()})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name > entries[j].name })
	keep := retention
	if keep < 1 {
		keep = 1
	}
	if len(entries) <= keep {
		return 0, nil
	}
	deleted := 0
	for _, item := range entries[keep:] {
		headers := map[string]string{"Authorization": davAuth(cfg)}
		resp, respBody, err := doWebDAVRequest(ctx, http.MethodDelete, item.href, headers, nil, 0)
		if err != nil {
			return deleted, fmt.Errorf("WebDAV delete failed for %s: %w", item.name, err)
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
			deleted++
			continue
		}
		return deleted, webdavResponseError(resp, respBody, fmt.Sprintf("WebDAV delete failed for %s", item.name))
	}
	return deleted, nil
}

func webdavFolderURL(cfg ScheduleConfig) (string, error) {
	parsed, err := secureURL(cfg.WebDAV.URL, "WebDAV URL")
	if err != nil {
		return "", err
	}
	u := *parsed
	u.Path = strings.TrimRight(u.Path, "/") + "/"
	u.RawQuery = ""
	return u.String(), nil
}

func davAuth(cfg ScheduleConfig) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(cfg.WebDAV.Username+":"+cfg.WebDAV.Password))
}

func davHeaders(cfg ScheduleConfig, depth string) map[string]string {
	return map[string]string{
		"Authorization": davAuth(cfg),
		"Depth":         depth,
		"Content-Type":  "application/xml",
	}
}

func ensureWebDAVFolder(ctx context.Context, cfg ScheduleConfig, folder string) error {
	headers := map[string]string{"Authorization": davAuth(cfg)}
	resp, body, err := doWebDAVRequest(ctx, "MKCOL", folder, headers, nil, 0)
	if err != nil {
		return fmt.Errorf("WebDAV folder check failed: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusMethodNotAllowed:
		return nil
	default:
		return webdavResponseError(resp, body, "WebDAV folder check failed")
	}
}

func doWebDAVRequest(ctx context.Context, method, target string, headers map[string]string, body io.Reader, contentLength int64) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, nil, err
	}
	if body != nil {
		req.ContentLength = contentLength
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := destinationHTTPClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp, nil, err
	}
	return resp, respBody, nil
}

func webdavResponseError(resp *http.Response, body []byte, context string) error {
	detail := strings.TrimSpace(string(body))
	if len(detail) > 300 {
		detail = detail[:300]
	}
	if detail == "" {
		detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("%s: %s (HTTP %d)", context, detail, resp.StatusCode)
}
