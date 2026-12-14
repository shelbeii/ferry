package engine

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/captain/ferry/internal/agent"
	"github.com/captain/ferry/internal/proto"
)

type fetchTestSystem struct{ agent.System }

func (fetchTestSystem) Lock(string, time.Duration) (func(), error) { return func() {}, nil }

func TestBackupLocalIdentity(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	e := &Engine{Getenv: func(k string) string {
		if k == "FERRY_BACKUP_AGE_IDENTITY" {
			return id.String()
		}
		return "wrong"
	}}
	b := &proto.BackupSpec{Action: "fetch", Name: "db", File: "db-20261212-120000.sql.gz.age", Items: []proto.BackupItem{{Name: "db", Upload: &proto.BackupUpload{Recipients: []string{id.Recipient().String()}}}}}
	if got, err := e.backupIdentity(b, ""); err != nil || got.String() != id.String() {
		t.Fatal("backup identity should take priority")
	}
	if opts, err := json.Marshal(BackupOptions{Identity: id.String()}); err != nil || bytes.Contains(opts, []byte(id.String())) {
		t.Fatal("task leaked identity")
	}
	e.Getenv = func(k string) string { return "" }
	if _, err := e.backupIdentity(b, ""); err == nil || !strings.Contains(err.Error(), "FERRY_AGE_IDENTITY") {
		t.Fatal("missing identity must fail locally")
	}
	b.Action = "remote"
	if got, err := e.backupIdentity(b, ""); err != nil || got != nil {
		t.Fatal("unrelated request read an identity")
	}
}

// 使用真实的客户端和 agent 编解码、模拟 SSH 及对象存储，不接触系统凭据库。
func TestBackupFetchRoundTrip(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	wrong, _ := age.GenerateX25519Identity()
	var plain, cipher bytes.Buffer
	z := gzip.NewWriter(&plain)
	if _, err := io.CopyN(z, rand.Reader, 256<<10); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	w, err := age.Encrypt(&cipher, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(plain.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"success", "wrong-key", "corrupt", "missing"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			env := filepath.Join(root, "s3.env")
			if err := os.WriteFile(env, []byte("S3_ACCESS_KEY_ID=AKID\nS3_SECRET_ACCESS_KEY=secret\n"), 0600); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("list-type") {
					fmt.Fprint(w, "<ListBucketResult/>")
					return
				}
				if mode == "missing" {
					w.WriteHeader(404)
					return
				}
				b := cipher.Bytes()
				if mode == "corrupt" {
					b = b[:len(b)-10]
				}
				w.Write(b)
			}))
			defer srv.Close()
			file := "db-20261212-120000.sql.gz"
			it := proto.BackupItem{Name: "db", Kind: "mysql", EnvFiles: []string{env}, Upload: &proto.BackupUpload{Endpoint: srv.URL, Bucket: "bkt", PathStyle: true, Encrypt: true, Recipients: []string{id.Recipient().String()}}}
			req := &proto.Request{Proto: proto.Version, Root: root, FerryDir: filepath.Join(root, "lib"), Actor: "tester", Backup: &proto.BackupSpec{Project: "test", Target: "server", Action: "fetch", Name: "db", File: file + ".age", Items: []proto.BackupItem{it}}}
			client, server := net.Pipe()
			defer client.Close()
			client.SetDeadline(time.Now().Add(10 * time.Second))
			server.SetDeadline(time.Now().Add(10 * time.Second))
			done := make(chan int, 1)
			var tx, rx bytes.Buffer
			go func() {
				defer server.Close()
				done <- agent.FetchBackupStream(fetchTestSystem{agent.NewSystem()}, server, io.MultiWriter(server, &rx))
			}()
			key := id
			if mode == "wrong-key" {
				key = wrong
			}
			res, err := exchangeBackup(client, io.MultiWriter(client, &tx), req, key, func(proto.Event) {})
			client.Close()
			rc := <-done
			audit, auditErr := os.ReadFile(filepath.Join(req.FerryDir, "audit.jsonl"))
			if auditErr != nil || !bytes.Contains(audit, []byte("backup-fetch")) {
				t.Fatalf("missing fetch audit: %v", auditErr)
			}
			for _, secret := range []string{id.String(), wrong.String()} {
				if bytes.Contains(tx.Bytes(), []byte(secret)) || bytes.Contains(rx.Bytes(), []byte(secret)) || bytes.Contains(audit, []byte(secret)) || strings.Contains(fmt.Sprint(err), secret) {
					t.Fatal("private key left client")
				}
			}
			line, _, _ := bytes.Cut(tx.Bytes(), []byte("\n"))
			if !json.Valid(line) || bytes.Contains(line, []byte(`"identity"`)) {
				t.Fatal("unexpected request fields")
			}
			dst := filepath.Join(root, "backups", "db", file)
			got, readErr := os.ReadFile(dst)
			if mode == "success" {
				if err != nil || rc != 0 || res == nil || res.RC != 0 || !bytes.Equal(got, plain.Bytes()) {
					t.Fatalf("fetch failed: %v rc=%d result=%+v file=%v", err, rc, res, readErr)
				}
			} else if rc == 0 || !os.IsNotExist(readErr) || (err == nil && (res == nil || res.RC == 0)) {
				t.Fatalf("failed fetch committed: rc=%d err=%v result=%+v", rc, err, res)
			}
		})
	}
}
