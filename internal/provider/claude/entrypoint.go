package claude

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
)

// entrypointScanLimit caps how many transcript lines isHeadless reads. Claude
// stamps the entrypoint on every user and assistant entry, so the first few
// carry it.
const entrypointScanLimit = 50

// isHeadless reports whether the transcript belongs to a headless run:
// `claude -p` writes "sdk-cli", and the Agent SDKs write "sdk-ts" or "sdk-py".
// An interactive session writes "cli". A transcript that cannot be read, or
// names no entrypoint, counts as interactive, so an error is never hidden for
// lack of evidence.
func isHeadless(transcriptPath string) bool {
	if transcriptPath == "" {
		return false
	}
	f, err := os.Open(transcriptPath)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for i := 0; i < entrypointScanLimit && scanner.Scan(); i++ {
		var entry struct {
			Entrypoint string `json:"entrypoint"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil || entry.Entrypoint == "" {
			continue
		}
		return strings.HasPrefix(entry.Entrypoint, "sdk-")
	}
	return false
}
