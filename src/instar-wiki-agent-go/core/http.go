package core

import (
	"io"
	"unicode/utf8"
)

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
