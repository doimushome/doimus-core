package backup

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
)

type Destination interface {
	Label() string
	Test(ctx context.Context, cfg ScheduleConfig) error
	Upload(ctx context.Context, cfg ScheduleConfig, filePath, filename string, size int64) error
	Prune(ctx context.Context, cfg ScheduleConfig, retention int) (int, error)
}

var destinationHTTPClient = &http.Client{Timeout: 20 * time.Minute}

var backupFilenameRe = regexp.MustCompile(`^doimus-backup-.*\.doimus$`)

func destinationFor(id string) (Destination, error) {
	switch id {
	case "s3":
		return S3Destination{}, nil
	case "webdav":
		return WebDAVDestination{}, nil
	default:
		return nil, fmt.Errorf("unsupported backup destination %q", id)
	}
}

func isBackupFilename(name string) bool {
	return backupFilenameRe.MatchString(name)
}

func filenameFromKey(key string) string {
	return path.Base(strings.ReplaceAll(key, "\\", "/"))
}
