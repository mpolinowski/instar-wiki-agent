package core

import (
	"context"
	"io"
	"net/http"
	"time"
	"unicode/utf8"
)

// httpGet is the shared fetcher (parity with agent.py's _http_get): the
// INSTAR User-Agent, the 20 s timeout, the lossy UTF-8 decode. The wiki
// tools and (Phase 8) the camera I/O both build on it.
func httpGet(client *http.Client, url string, timeout time.Duration) (string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", UserAgent)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &httpStatusError{StatusCode: resp.StatusCode, URL: url}
	}
	body, err := readAllLossy(resp.Body)
	if err != nil {
		return "", err
	}
	return body, nil
}

type httpStatusError struct {
	StatusCode int
	URL        string
}

func (e *httpStatusError) Error() string {
	return "HTTP " + http.StatusText(e.StatusCode) + " fetching " + e.URL
}

// readAllLossy reads the whole body. The decode half is fixUtf8 (see
// below); the read half keeps every byte it is handed.
func readAllLossy(r io.Reader) (string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	return fixUtf8(string(data)), nil
}

// fixUtf8 replicates a lossy UTF-8 decode: every malformed byte becomes the
// replacement character (U+FFFD) instead of raising, the same observable
// behaviour Python's errors="replace" gives the agent.
func fixUtf8(s string) string {
	var out []byte
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			out = append(out, []byte("\uFFFD")...)
			i++
			continue
		}
		out = append(out, s[i:i+size]...)
		i += size
	}
	return string(out)
}
