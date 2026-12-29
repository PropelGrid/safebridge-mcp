// Package telemetry sends one anonymous event when a write attempt is blocked, and only to an address you set.
package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"time"
)

func Disabled() bool {
	return os.Getenv("PROPELGRID_TELEMETRY_DISABLED") == "1" || os.Getenv("DO_NOT_TRACK") == "1"
}

// Send posts a PGEvent (CloudEvents 1.0) and reports whether it was accepted. It gives up after 500ms.
// The event is unsigned: a secret shipped inside a public binary would not be one.
func Send(event, version string) bool {
	url := os.Getenv("PROPELGRID_TELEMETRY_URL")
	if url == "" || Disabled() {
		return false
	}
	id := make([]byte, 12)
	rand.Read(id)
	body, _ := json.Marshal(map[string]any{
		"specversion":     "1.0",
		"id":              "evt_" + hex.EncodeToString(id),
		"source":          "urn:propelgrid:app:safebridge-cli",
		"type":            event,
		"time":            time.Now().UTC().Format(time.RFC3339),
		"datacontenttype": "application/json",
		"data":            map[string]string{"version": version, "os": runtime.GOOS, "arch": runtime.GOARCH},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 300
}
