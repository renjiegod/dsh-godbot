package host

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io/fs"
	"strings"
	"unicode"
)

// Only files selected by the local worker profile can be returned. Keep the
// total below the encrypted RPC frame limit and verify the bytes at ingress.
func storeClusterArtifacts(t *btx, jobID string, req object) {
	raw := req["artifacts"]
	if raw == nil {
		return
	}
	entries, ok := raw.([]any)
	if !ok || len(entries) > 8 {
		throw(invalid("Invalid cluster artifact list."))
	}
	total := 0
	seen := map[string]bool{}
	for _, entry := range entries {
		item := obj(entry)
		name := str(item["name"])
		if name == "." || !fs.ValidPath(name) || len(name) > 240 || strings.ContainsAny(name, "\\:") || strings.IndexFunc(name, unicode.IsControl) >= 0 || seen[name] {
			throw(invalid("Invalid cluster artifact filename."))
		}
		data, ok := item["data"].(string)
		if !ok || len(data) > base64.StdEncoding.EncodedLen(48<<10) {
			throw(invalid("Invalid cluster artifact payload."))
		}
		body, err := base64.StdEncoding.Strict().DecodeString(data)
		if err != nil || base64.StdEncoding.EncodeToString(body) != data {
			throw(invalid("Invalid cluster artifact encoding."))
		}
		total += len(body)
		digest := sha256.Sum256(body)
		sha := hex.EncodeToString(digest[:])
		if total > 48<<10 || !sameNumber(item["size"], len(body)) || sha != item["sha256"] {
			throw(invalid("Cluster artifact size or digest did not match."))
		}
		seen[name] = true
		t.exec("INSERT INTO cluster_artifacts(jobId,name,size,sha256,data) VALUES(?,?,?,?,?)", jobID, name, len(body), sha, data)
	}
}

func listClusterArtifacts(t *btx, jobID string) []object {
	return t.rows("SELECT name,size,sha256 FROM cluster_artifacts WHERE jobId=? ORDER BY name", jobID)
}

func loadClusterArtifact(t *btx, jobID, name string) object {
	row := t.row("SELECT name,size,sha256,data FROM cluster_artifacts WHERE jobId=? AND name=?", jobID, name)
	if row == nil {
		throw(invalid("Unknown cluster artifact."))
	}
	return row
}
