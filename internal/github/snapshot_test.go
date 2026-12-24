package github_test

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-code-reviewer/internal/github"
)

func TestRejectWrongGitObjects(t *testing.T) {
	for _, bad := range []string{"commit", "tree", "truncated", "blob", "id"} {
		t.Run(bad, func(t *testing.T) {
			tree, blob := strings.Repeat("3", 40), strings.Repeat("4", 40)
			src := source()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test" {
					t.Error("missing authorization")
				}
				out := json.NewEncoder(w)
				switch r.URL.Path {
				case "/repos/acme/demo/git/commits/" + src.HeadSHA:
					sha := src.HeadSHA
					if bad == "commit" {
						sha = src.BaseSHA
					}
					if bad == "id" {
						tree = "../untrusted"
					}
					out.Encode(map[string]any{"sha": sha, "tree": map[string]string{"sha": tree}})
				case "/repos/acme/demo/git/trees/" + tree:
					if bad == "commit" || bad == "id" || r.URL.Query().Get("recursive") != "1" {
						t.Error("invalid tree request")
					}
					sha := tree
					if bad == "tree" {
						sha = src.BaseSHA
					}
					out.Encode(map[string]any{"sha": sha, "truncated": bad == "truncated", "tree": []map[string]any{{"path": "a.go", "type": "blob", "mode": "100644", "sha": blob, "size": 3}}})
				case "/repos/acme/demo/git/blobs/" + blob:
					if bad != "blob" {
						t.Error("unexpected blob read")
					}
					out.Encode(map[string]any{"sha": blob, "content": "YWJj", "encoding": "base64"})
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			c, _ := github.NewClient(srv.URL, "test", time.Second)
			if _, err := c.LoadGo(context.Background(), src, []string{"a.go"}); err == nil {
				t.Fatal("accepted invalid git data")
			}
		})
	}
}

func TestSnapshotPrioritizesImportedPackageWithinLimit(t *testing.T) {
	src := source()
	tree := strings.Repeat("3", 40)
	var entries []map[string]any
	content := map[string]string{}
	add := func(path, code, mode string) {
		id := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(code), code))))
		entries = append(entries, map[string]any{"type": "blob", "mode": mode, "path": path, "sha": id, "size": len(code)})
		content[id] = code
	}
	add("app/new.go", "package app\nimport d \"example.org/project/z/data\"\nfunc f()int{return d.Value()}", "100644")
	add("z/data/value.go", "package data\nfunc Value()int{return 1}", "100644")
	add("app/link.go", "package malicious", "120000")
	add("vendor/test.go", "package malicious", "100644")
	for i := 0; i < 23; i++ {
		add(fmt.Sprintf("aaa/extra%d.go", i), fmt.Sprintf("package aaa\nconst N%d = 1", i), "100644")
	}
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		switch r.URL.Path {
		case "/repos/acme/demo/git/commits/" + src.HeadSHA:
			enc.Encode(map[string]any{"sha": src.HeadSHA, "tree": map[string]string{"sha": tree}})
		case "/repos/acme/demo/git/trees/" + tree:
			enc.Encode(map[string]any{"sha": tree, "tree": entries})
		default:
			id := strings.TrimPrefix(r.URL.Path, "/repos/acme/demo/git/blobs/")
			reads.Add(1)
			if content[id] == "" || content[id] == "package malicious" {
				t.Error("unexpected blob")
			}
			enc.Encode(map[string]any{"sha": id, "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content[id]))})
		}
	}))
	defer srv.Close()
	c, _ := github.NewClient(srv.URL, "", 3*time.Second)
	c.MaxSourceFiles = 16
	snap, err := c.LoadGo(context.Background(), src, []string{"app/new.go"})
	if err != nil || !snap.Partial || len(snap.Files) != 16 || reads.Load() != 16 || snap.Files["z/data/value.go"] == "" || snap.Files["app/new.go"] == "" {
		t.Fatal(err, snap)
	}
	// 验证未进入初始 16 文件集合的合法文件可按需读取，且同任务内缓存复用不重复请求 GitHub。
	if snap.ReadFile == nil {
		t.Fatal("missing on-demand reader")
	}
	var missingPath string
	for _, p := range snap.AllPaths {
		if snap.Files[p] == "" {
			missingPath = p
			break
		}
	}
	if missingPath == "" {
		t.Fatal("expected unindexed path in AllPaths")
	}
	beforeReads := reads.Load()
	body, err := snap.ReadFile(context.Background(), missingPath)
	if err != nil || body == "" || reads.Load() != beforeReads+1 {
		t.Fatalf("on-demand read failed: body=%q err=%v reads=%d", body, err, reads.Load())
	}
	body2, err := snap.ReadFile(context.Background(), missingPath)
	if err != nil || body2 != body || reads.Load() != beforeReads+1 {
		t.Fatalf("on-demand cache missed: reads=%d", reads.Load())
	}
}

func TestSnapshotGoModAndCallerReservation(t *testing.T) {
	src := source()
	tree := strings.Repeat("3", 40)
	var entries []map[string]any
	content := map[string]string{}
	add := func(path, code string) {
		id := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(code), code))))
		entries = append(entries, map[string]any{"type": "blob", "mode": "100644", "path": path, "sha": id, "size": len(code)})
		content[id] = code
	}
	add("go.mod", "module example.com/app\n\ngo 1.25\n")
	add("internal/repository/postgres.go", "package repository\nimport \"example.com/app/internal/model\"\nfunc Complete(m model.Item) {}\n")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("internal/repository/extra%d.go", i), fmt.Sprintf("package repository\nconst R%d = %d\n", i, i))
		add(fmt.Sprintf("internal/model/m%d.go", i), fmt.Sprintf("package model\ntype M%d struct{}\n", i))
	}
	add("internal/model/item.go", "package model\ntype Item struct{}\n")
	add("internal/service/review.go", "package service\nfunc Run() {}\n")
	add("cmd/ab-eval/main.go", "package main\nfunc main() {}\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		switch r.URL.Path {
		case "/repos/acme/demo/git/commits/" + src.HeadSHA:
			enc.Encode(map[string]any{"sha": src.HeadSHA, "tree": map[string]string{"sha": tree}})
		case "/repos/acme/demo/git/trees/" + tree:
			enc.Encode(map[string]any{"sha": tree, "tree": entries})
		default:
			id := strings.TrimPrefix(r.URL.Path, "/repos/acme/demo/git/blobs/")
			enc.Encode(map[string]any{"sha": id, "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content[id]))})
		}
	}))
	defer srv.Close()

	c, _ := github.NewClient(srv.URL, "", 3*time.Second)
	c.MaxSourceFiles = 16
	snap, err := c.LoadGo(context.Background(), src, []string{"internal/repository/postgres.go"})
	if err != nil {
		t.Fatal(err)
	}
	if snap.ModulePath != "example.com/app" {
		t.Fatalf("module=%q", snap.ModulePath)
	}
	if snap.Files["internal/service/review.go"] == "" {
		t.Fatalf("expected sibling caller internal/service/review.go in balanced snapshot, got keys=%v", len(snap.Files))
	}
}
