package google

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/goproxy/goproxy-core/internal/stt/flacenc"
)

// maxResponseBytes caps how much of an STT response body is read; real
// bodies are KBs.
const maxResponseBytes = 4 << 20

// Batch transcribes a complete utterance. It returns "" (no error) when the
// service recognized no speech. A transport/HTTP failure returns an error.
func (c *Client) Batch(ctx context.Context, pcm []int16) (string, error) {
	if len(pcm) == 0 {
		return "", fmt.Errorf("no audio to transcribe")
	}
	q := url.Values{}
	q.Set("client", "chromium")
	q.Set("lang", c.Lang)
	q.Set("key", c.Key)
	q.Set("pFilter", "0")

	body := flacenc.Encode(pcm)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, batchURL+"?"+q.Encode(),
		bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "audio/x-flac; rate=16000")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &HTTPError{StatusCode: resp.StatusCode, Body: string(raw)}
	}
	return ParseBatch(raw), nil
}

type batchLine struct {
	Result []struct {
		Alternative []struct {
			Transcript string  `json:"transcript"`
			Confidence float64 `json:"confidence"`
		} `json:"alternative"`
	} `json:"result"`
}

// ParseBatch picks the best transcript from Google's newline-delimited JSON
// body: highest confidence wins, later lines break ties (the reference
// parser's rule).
func ParseBatch(body []byte) string {
	best := ""
	bestConf := -1.0
	bestLine := -1
	for lineNo, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var parsed batchLine
		if err := json.Unmarshal(line, &parsed); err != nil {
			continue
		}
		for _, res := range parsed.Result {
			for _, alt := range res.Alternative {
				if alt.Transcript == "" {
					continue
				}
				if alt.Confidence > bestConf ||
					(alt.Confidence == bestConf && lineNo > bestLine) {
					best = alt.Transcript
					bestConf = alt.Confidence
					bestLine = lineNo
				}
			}
		}
	}
	return best
}
