// Package google speaks to Google's free dictation STT service — the same
// endpoint Android's SpeechRecognizer and Chromium's speech input use. It is
// a Go port of the esp32s3-voice-assistant reference
// (components/google_stt/src/google_stt.c):
//
//   - Batch: POST 16 kHz mono FLAC to /speech-api/v2/recognize, parse the
//     newline-delimited JSON response and keep the highest-confidence
//     transcript.
//   - Streaming: full-duplex /speech-api/full-duplex/v1 (down GET + up POST
//     with a chunked FLAC body); downstream frames are 4-byte big-endian
//     length-prefixed protobuf SpeechRecognitionEvent messages.
//
// Both paths need 16 kHz mono int16 PCM; the FLAC encoding happens in
// internal/stt/flacenc.
package google

import (
	"net"
	"net/http"
	"time"
)

const (
	// DefaultLang is the reference default (Armenian).
	DefaultLang = "hy-AM"
	// DefaultKey is the public Chromium API key the reference uses.
	DefaultKey = "AIzaSyBOti4mM-6x9WDnZIjIeyEU21OpBXqWBgw"

	batchURL  = "https://www.google.com/speech-api/v2/recognize"
	duplexURL = "https://www.google.com/speech-api/full-duplex/v1"
)

// Client performs STT requests for one language/key pair.
type Client struct {
	Key  string
	Lang string
	HTTP *http.Client
}

// New returns a client. Empty key/lang fall back to the reference defaults.
func New(key, lang string) *Client {
	if key == "" {
		key = DefaultKey
	}
	if lang == "" {
		lang = DefaultLang
	}
	return &Client{Key: key, Lang: lang, HTTP: newHTTPClient()}
}

// newHTTPClient forces HTTP/1.1: the full-duplex pair relies on two
// independent chunked transfers, which the reference verifies over 1.1.
func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          4,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
	}
}

// HTTPError reports a non-2xx upstream response.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	body := e.Body
	if len(body) > 200 {
		body = body[:200]
	}
	if body == "" {
		return http.StatusText(e.StatusCode)
	}
	return http.StatusText(e.StatusCode) + ": " + body
}
