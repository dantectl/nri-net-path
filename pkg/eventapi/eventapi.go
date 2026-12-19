// Package eventapi sends the integration's events straight to the New Relic
// Event API, for running without the infrastructure agent (for example on a
// Mac). Events keep their attributes; the SDK "summary" becomes the eventType,
// so they land as NetworkPathSample and NetworkPathHopSample.
package eventapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/newrelic/infra-integrations-sdk/v4/data/event"
)

// Config holds where to send events. The key is read from a file so it never
// appears in a process list, a plist or a log.
type Config struct {
	AccountID string
	Key       string
	Region    string // "US" (default) or "EU"
}

// FromEnv returns a config when NR_ACCOUNT_ID and NR_INGEST_KEY_FILE (or
// NR_INGEST_KEY) are set, and ok=false otherwise.
func FromEnv() (Config, bool, error) {
	c := Config{AccountID: os.Getenv("NR_ACCOUNT_ID"), Region: strings.ToUpper(os.Getenv("NR_REGION"))}
	if c.AccountID == "" {
		return c, false, nil
	}
	if f := os.Getenv("NR_INGEST_KEY_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return c, false, fmt.Errorf("read NR_INGEST_KEY_FILE: %w", err)
		}
		c.Key = strings.TrimSpace(string(b))
	} else {
		c.Key = os.Getenv("NR_INGEST_KEY")
	}
	if c.Key == "" {
		return c, false, fmt.Errorf("NR_ACCOUNT_ID is set but no ingest key (NR_INGEST_KEY_FILE)")
	}
	return c, true, nil
}

func (c Config) endpoint() string {
	host := "insights-collector.newrelic.com"
	if c.Region == "EU" {
		host = "insights-collector.eu01.nr-data.net"
	}
	return fmt.Sprintf("https://%s/v1/accounts/%s/events", host, c.AccountID)
}

// Post sends events in batches of 1,000. A licence key goes in Api-Key and an
// Insights insert key in X-Insert-Key; if the first is refused the second is tried.
func Post(c Config, events []*event.Event, extra map[string]interface{}) error {
	rows := make([]map[string]interface{}, 0, len(events))
	for _, e := range events {
		m := map[string]interface{}{}
		for k, v := range e.Attributes {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		m["eventType"] = e.Summary
		m["summary"] = e.Summary
		m["timestamp"] = e.Timestamp * 1000
		rows = append(rows, m)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	for start := 0; start < len(rows); start += 1000 {
		end := start + 1000
		if end > len(rows) {
			end = len(rows)
		}
		body, err := json.Marshal(rows[start:end])
		if err != nil {
			return err
		}
		var gz bytes.Buffer
		w := gzip.NewWriter(&gz)
		w.Write(body)
		w.Close()
		var lastErr error
		for _, header := range []string{"Api-Key", "X-Insert-Key"} {
			req, _ := http.NewRequest("POST", c.endpoint(), bytes.NewReader(gz.Bytes()))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			req.Header.Set(header, c.Key)
			resp, err := client.Do(req)
			if err != nil {
				lastErr = err
				break
			}
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode < 300 {
				lastErr = nil
				break
			}
			lastErr = fmt.Errorf("event API returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
			if resp.StatusCode != 403 && resp.StatusCode != 401 {
				break
			}
		}
		if lastErr != nil {
			return lastErr
		}
	}
	return nil
}
