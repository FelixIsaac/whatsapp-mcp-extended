package whatsapp

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"whatsapp-bridge/internal/logsafe"
)

// encryptedOverhead is the room the size cap leaves for the padding and MAC
// that WhatsApp adds to encrypted media.
const encryptedOverhead = 64

var errMediaTooLarge = errors.New("media exceeds MEDIA_MAX_DOWNLOAD_MB")

type downloadLimitKey struct{}

// withDownloadLimit marks ctx so that limitTransport caps the response body.
// Requests without the mark, such as history sync and app state, are not limited.
func withDownloadLimit(ctx context.Context, maxBytes int64) context.Context {
	return context.WithValue(ctx, downloadLimitKey{}, maxBytes+encryptedOverhead)
}

// limitTransport fails the body read of marked requests once it passes the limit.
type limitTransport struct{ base http.RoundTripper }

// RoundTrip implements http.RoundTripper.
func (t limitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	limit, ok := req.Context().Value(downloadLimitKey{}).(int64)
	if err != nil || !ok {
		return resp, err
	}
	// The error comes from Read rather than RoundTrip: http.Client wraps the
	// latter in a net.Error, which whatsmeow would retry.
	body := &limitedBody{ReadCloser: resp.Body, remaining: limit}
	if resp.ContentLength > limit {
		body.remaining = -1
	}
	resp.Body = body
	return resp, nil
}

type limitedBody struct {
	io.ReadCloser
	remaining int64
}

// Read implements io.Reader.
func (b *limitedBody) Read(p []byte) (int, error) {
	if b.remaining < 0 {
		return 0, errMediaTooLarge
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining < 0 {
		return 0, errMediaTooLarge
	}
	return n, err
}

// chatDirName matches the per-chat folders that auto-download creates under store/.
var chatDirName = regexp.MustCompile(`_(s\.whatsapp\.net|g\.us|c\.us|lid|hosted|hosted\.lid|bot|newsletter|broadcast)$`)

// sweepMedia deletes downloaded media last written before cutoff and returns how
// many files it removed. It only looks inside storeDir/media and the per-chat
// folders, so the databases at the store root are never touched.
func sweepMedia(storeDir string, cutoff time.Time) (int, error) {
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || (entry.Name() != "media" && !chatDirName.MatchString(entry.Name())) {
			continue
		}
		err := filepath.WalkDir(filepath.Join(storeDir, entry.Name()), func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			info, err := d.Info()
			if err != nil || !info.ModTime().Before(cutoff) {
				return err
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			removed++
			return nil
		})
		errs = append(errs, err)
	}
	return removed, errors.Join(errs...)
}

// MaxMediaDownloadBytes returns the media size cap, or 0 when there is none.
func (c *Client) MaxMediaDownloadBytes() int64 {
	return int64(c.cfg.MediaMaxDownloadMB) << 20
}

// StartMediaRetention deletes downloaded media older than MEDIA_RETENTION_DAYS,
// now and then hourly. It does nothing when the setting is unset.
func (c *Client) StartMediaRetention() {
	days := c.cfg.MediaRetentionDays
	if days == 0 {
		return
	}
	c.logger.Infof("Media retention: deleting downloaded media older than %d days", days)
	go func() {
		for {
			removed, err := sweepMedia("store", time.Now().AddDate(0, 0, -int(days)))
			if err != nil {
				c.logger.Warnf("Media retention: %v", logsafe.Cause(err))
			}
			if removed > 0 {
				c.logger.Infof("Media retention: removed %d files", removed)
			}
			time.Sleep(time.Hour)
		}
	}()
}
