package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// zmember is one entry of a test archive.
type zmember struct {
	name    string
	data    []byte
	mode    os.FileMode
	deflate bool
}

func zipOf(t *testing.T, ms ...zmember) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, m := range ms {
		h := &zip.FileHeader{Name: m.name, Method: zip.Store}
		if m.deflate {
			h.Method = zip.Deflate
		}
		if m.mode != 0 {
			h.SetMode(m.mode)
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(m.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// startImport posts the archive and returns the status and the import id.
func startImport(e *env, who, query string, archive []byte) (int, string, map[string]any) {
	e.t.Helper()
	st, _, raw := e.callBytes(http.MethodPost, "/v1/knowledge/imports?"+query, who, "application/zip", archive)
	out := decodeBody(e.t, raw)
	id, _ := out["importId"].(string)
	return st, id, out
}

func getImport(e *env, who, id string) (int, map[string]any) {
	e.t.Helper()
	return e.call("GET", "/v1/knowledge/imports/"+id, who, nil)
}

// importEntries indexes the entries of an import by their path.
func importEntries(imp map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	if es, ok := imp["entries"].([]any); ok {
		for _, x := range es {
			m := x.(map[string]any)
			out[m["path"].(string)] = m
		}
	}
	return out
}

func importCount(imp map[string]any, key string) int {
	c, _ := imp["counts"].(map[string]any)
	f, _ := c[key].(float64)
	return int(f)
}

// ownerScan runs a one-row query as the schema owner (the tests look at every tenant) into several destinations.
func ownerScan(t *testing.T, ownerURL, sql string, dests []any, args ...any) error {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return conn.QueryRow(ctx, sql, args...).Scan(dests...)
}
