//go:build !nowebdav
// +build !nowebdav

/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package object

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
)

type yun139FakeFile struct {
	id       string
	parent   string
	name     string
	typeName string
	data     []byte
	hash     string
}

type yun139FakeUpload struct {
	fileID string
	parts  map[int][]byte
}

type yun139FakeServer struct {
	testing.TB
	mu          sync.Mutex
	nextID      int
	files       map[string]*yun139FakeFile
	children    map[string]map[string]string
	uploads     map[string]*yun139FakeUpload
	server      *httptest.Server
	ignoreRange bool
	routeCalls  int
	urlCalls    int
}

func newYun139FakeServer(t testing.TB) *yun139FakeServer {
	fake := &yun139FakeServer{
		TB:       t,
		nextID:   1,
		files:    make(map[string]*yun139FakeFile),
		children: map[string]map[string]string{"/": {}},
		uploads:  make(map[string]*yun139FakeUpload),
	}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *yun139FakeServer) newID(prefix string) string {
	id := fmt.Sprintf("%s-%d", prefix, f.nextID)
	f.nextID++
	return id
}

func (f *yun139FakeServer) writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func (f *yun139FakeServer) list(parent string) []map[string]any {
	children := f.children[parent]
	result := make([]map[string]any, 0, len(children))
	for name, id := range children {
		file := f.files[id]
		result = append(result, map[string]any{
			"fileId":    file.id,
			"name":      name,
			"size":      len(file.data),
			"type":      file.typeName,
			"createdAt": "2026-09-19T00:00:00.000+08:00",
			"updatedAt": "2026-09-19T00:00:00.000+08:00",
			"hash":      file.hash,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i]["name"].(string) < result[j]["name"].(string) })
	return result
}

func (f *yun139FakeServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/upload/") {
		f.handleUpload(w, r)
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/download/") {
		f.handleDownload(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Basic token" {
		f.Errorf("missing Authorization header: %q", r.Header.Get("Authorization"))
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/hcy")
	switch path {
	case "/route":
		f.mu.Lock()
		f.routeCalls++
		f.mu.Unlock()
		f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{
			"routePolicyList": []map[string]any{{"modName": "personal", "httpsUrl": f.server.URL + "/hcy"}},
		}})
	case "/file/list":
		f.handleList(w, r)
	case "/file/create":
		f.handleCreate(w, r)
	case "/file/getDownloadUrl":
		var body struct {
			FileID string `json:"fileId"`
		}
		f.decode(r, &body)
		f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{"url": f.server.URL + "/download/" + body.FileID}})
	case "/file/complete":
		f.handleComplete(w, r)
	case "/file/getUploadUrl":
		f.handleUploadURL(w, r)
	case "/recyclebin/batchTrash":
		f.handleTrash(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *yun139FakeServer) decode(r *http.Request, value any) {
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		f.Fatalf("decode request: %v", err)
	}
}

func (f *yun139FakeServer) handleList(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ParentID string `json:"parentFileId"`
	}
	f.decode(r, &body)
	f.mu.Lock()
	items := f.list(body.ParentID)
	f.mu.Unlock()
	f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{"items": items, "nextPageCursor": ""}})
}

func (f *yun139FakeServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ParentID   string           `json:"parentFileId"`
		Name       string           `json:"name"`
		Type       string           `json:"type"`
		Size       int64            `json:"size"`
		Hash       string           `json:"contentHash"`
		Parts      []yun139PartPlan `json:"partInfos"`
		RenameMode string           `json:"fileRenameMode"`
	}
	f.decode(r, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.children[body.ParentID] == nil {
		f.children[body.ParentID] = make(map[string]string)
	}
	if body.Type == "folder" {
		if id, ok := f.children[body.ParentID][body.Name]; ok {
			f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{"fileId": id}})
			return
		}
		id := f.newID("dir")
		f.files[id] = &yun139FakeFile{id: id, parent: body.ParentID, name: body.Name, typeName: "folder"}
		f.children[id] = make(map[string]string)
		f.children[body.ParentID][body.Name] = id
		f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{"fileId": id}})
		return
	}
	name := body.Name
	if oldID, ok := f.children[body.ParentID][name]; ok {
		old := f.files[oldID]
		if old.hash == body.Hash && int64(len(old.data)) == body.Size {
			f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{"exist": true, "fileId": oldID, "fileName": name}})
			return
		}
		if body.RenameMode == "auto_rename" {
			name += " (1)"
		}
	}
	id := f.newID("file")
	f.files[id] = &yun139FakeFile{id: id, parent: body.ParentID, name: name, typeName: "file", hash: body.Hash}
	f.children[body.ParentID][name] = id
	uploadID := f.newID("upload")
	f.uploads[uploadID] = &yun139FakeUpload{fileID: id, parts: make(map[int][]byte)}
	partInfos := make([]map[string]any, 0, len(body.Parts))
	for _, part := range body.Parts {
		partInfos = append(partInfos, map[string]any{"partNumber": part.PartNumber, "uploadUrl": f.server.URL + "/upload/" + uploadID + "/" + fmt.Sprint(part.PartNumber)})
	}
	f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{"fileId": id, "fileName": name, "uploadId": uploadID, "partInfos": partInfos}})
}

func (f *yun139FakeServer) handleUploadURL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UploadID string           `json:"uploadId"`
		Parts    []yun139PartPlan `json:"partInfos"`
	}
	f.decode(r, &body)
	f.mu.Lock()
	f.urlCalls++
	upload := f.uploads[body.UploadID]
	f.mu.Unlock()
	if upload == nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	partInfos := make([]map[string]any, 0, len(body.Parts))
	for _, part := range body.Parts {
		partInfos = append(partInfos, map[string]any{
			"partNumber": part.PartNumber,
			"uploadUrl":  f.server.URL + "/upload/" + body.UploadID + "/" + fmt.Sprint(part.PartNumber),
		})
	}
	// Return the URLs in reverse order to ensure the client matches by part number.
	sort.Slice(partInfos, func(i, j int) bool { return i > j })
	f.writeJSON(w, map[string]any{"success": true, "data": map[string]any{
		"fileId": upload.fileID, "uploadId": body.UploadID, "partInfos": partInfos,
	}})
}

func (f *yun139FakeServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/upload/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	partNumber := 0
	_, _ = fmt.Sscan(parts[1], &partNumber)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	if upload := f.uploads[parts[0]]; upload != nil {
		upload.parts[partNumber] = body
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (f *yun139FakeServer) handleComplete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UploadID string `json:"uploadId"`
	}
	f.decode(r, &body)
	f.mu.Lock()
	upload := f.uploads[body.UploadID]
	if upload == nil {
		f.mu.Unlock()
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	file := f.files[upload.fileID]
	var data []byte
	for i := 1; ; i++ {
		part, ok := upload.parts[i]
		if !ok {
			break
		}
		data = append(data, part...)
	}
	file.data = data
	delete(f.uploads, body.UploadID)
	f.mu.Unlock()
	f.writeJSON(w, map[string]any{"success": true})
}

func (f *yun139FakeServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/download/")
	f.mu.Lock()
	file := f.files[id]
	var data []byte
	if file != nil {
		data = append([]byte(nil), file.data...)
	}
	f.mu.Unlock()
	if file == nil {
		http.NotFound(w, r)
		return
	}
	if f.ignoreRange || r.Header.Get("Range") == "" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	rangeValue := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
	var start, end int
	if _, err := fmt.Sscanf(rangeValue, "%d-%d", &start, &end); err != nil || start < 0 || start >= len(data) {
		http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if end >= len(data) {
		end = len(data) - 1
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(data[start : end+1])
}

func (f *yun139FakeServer) handleTrash(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FileIDs []string `json:"fileIds"`
	}
	f.decode(r, &body)
	f.mu.Lock()
	for _, id := range body.FileIDs {
		if file := f.files[id]; file != nil {
			delete(f.children[file.parent], file.name)
			delete(f.children, id)
			delete(f.files, id)
		}
	}
	f.mu.Unlock()
	f.writeJSON(w, map[string]any{"success": true})
}

func newTestYun139(t testing.TB, fake *yun139FakeServer) *yun139 {
	store, err := newYun139(fake.server.URL+"?root-id=%2F&upload-part-size=4&max-controls=16", "account", "", "token")
	if err != nil {
		t.Fatalf("newYun139: %v", err)
	}
	return store.(*yun139)
}

func TestYun139KeyMapping(t *testing.T) {
	if !IsSupported("yun139") {
		t.Fatal("yun139 storage is not registered")
	}
	keys := []string{"volume/chunks/0/1/2_0_4194304", "中文/空 格", "emoji/😀"}
	for _, key := range keys {
		encoded := encodeYun139Key(key)
		if strings.ContainsAny(encoded, "/+") {
			t.Fatalf("encoded key contains path or padded base64 characters: %q", encoded)
		}
		decoded, err := decodeYun139Key(encoded)
		if err != nil || decoded != key {
			t.Fatalf("key round trip failed: %q -> %q, %v", key, decoded, err)
		}
	}
	if got := bucketForYun139Key("abc"); got != "BA" {
		t.Fatalf("unexpected bucket: %s", got)
	}
	if got := yun139Sign("{}", "2026-09-19 00:00:00", "0123456789abcdef"); len(got) != 32 || got != strings.ToUpper(got) {
		t.Fatalf("unexpected signature: %s", got)
	}
	if got := base64.RawURLEncoding.EncodeToString([]byte("/")); got == "" {
		t.Fatal("base64 sanity check failed")
	}
}

func TestYun139ObjectStorageSemantics(t *testing.T) {
	fake := newYun139FakeServer(t)
	store := newTestYun139(t, fake)
	ctx := context.Background()
	if err := store.Create(ctx); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.Create(ctx); err != nil {
		t.Fatalf("Create should be idempotent: %v", err)
	}

	content := []byte("hello yun139")
	if err := store.Put(ctx, "volume/b", bytes.NewReader(content)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Put(ctx, "volume/a", bytes.NewReader([]byte("a"))); err != nil {
		t.Fatalf("Put second object: %v", err)
	}
	if err := store.Put(ctx, "volume/b", bytes.NewReader(content)); err != nil {
		t.Fatalf("same-content Put should be idempotent: %v", err)
	}
	if err := store.Put(ctx, "volume/b", bytes.NewReader([]byte("different"))); !errors.Is(err, errYun139Conflict) {
		t.Fatalf("different-content Put should conflict, got %v", err)
	}

	reader, err := store.Get(ctx, "volume/b", 2, 5)
	if err != nil {
		t.Fatalf("Get range: %v", err)
	}
	rangeData, _ := io.ReadAll(reader)
	reader.Close()
	if string(rangeData) != "llo y" {
		t.Fatalf("unexpected range: %q", rangeData)
	}

	head, err := store.Head(ctx, "volume/b")
	if err != nil || head.Size() != int64(len(content)) {
		t.Fatalf("Head: %#v, %v", head, err)
	}
	objects, more, token, err := store.List(ctx, "volume/", "", "", "", 1, false)
	if err != nil || !more || len(objects) != 1 || token == "" {
		t.Fatalf("List first page: %v, %t, %q, %d", err, more, token, len(objects))
	}
	next, more, _, err := store.List(ctx, "volume/", "", token, "", 10, false)
	if err != nil || more || len(next) != 1 || next[0].Key() != "volume/b" {
		t.Fatalf("List second page: %v, %t, %#v", err, more, next)
	}

	if err := store.Delete(ctx, "volume/b"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.Delete(ctx, "volume/b"); err != nil {
		t.Fatalf("repeated Delete: %v", err)
	}
	if _, err := store.Head(ctx, "volume/b"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Head after Delete: %v", err)
	}
}

func TestYun139RejectsIgnoredRange(t *testing.T) {
	fake := newYun139FakeServer(t)
	fake.ignoreRange = true
	store := newTestYun139(t, fake)
	if err := store.Put(context.Background(), "range", bytes.NewReader([]byte("0123456789"))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	reader, err := store.Get(context.Background(), "range", 1, 2)
	if reader != nil {
		reader.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "HTTP 206") {
		t.Fatalf("ignored Range should fail, got %v", err)
	}
}

func TestYun139DiscoversPersonalRoute(t *testing.T) {
	fake := newYun139FakeServer(t)
	store := newTestYun139(t, fake)
	store.routeEnabled = true
	store.routeURL = fake.server.URL + "/route"
	if err := store.Create(context.Background()); err != nil {
		t.Fatalf("Create with route discovery: %v", err)
	}
	if fake.routeCalls != 1 {
		t.Fatalf("route discovery calls = %d, want 1", fake.routeCalls)
	}
	if got := store.endpoint.Path; got != "/hcy" {
		t.Fatalf("discovered endpoint path = %q, want /hcy", got)
	}
}

func TestYun139RefreshesRouteAfterEndpointFailure(t *testing.T) {
	fake := newYun139FakeServer(t)
	store := newTestYun139(t, fake)
	store.routeEnabled = true
	store.routeURL = fake.server.URL + "/route"
	if err := store.Create(context.Background()); err != nil {
		t.Fatalf("Create with route discovery: %v", err)
	}
	store.endpointMu.Lock()
	store.endpoint.Path = "/stale"
	store.endpointMu.Unlock()
	if _, err := store.Head(context.Background(), "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Head after route refresh: %v", err)
	}
	if fake.routeCalls != 2 {
		t.Fatalf("route discovery calls = %d, want 2 after refresh", fake.routeCalls)
	}
}

func TestYun139UploadsMoreThanOneHundredParts(t *testing.T) {
	fake := newYun139FakeServer(t)
	store := newTestYun139(t, fake)
	store.partSize = 1
	content := bytes.Repeat([]byte("x"), yun139MaxPartURLs+1)
	if err := store.Put(context.Background(), "many-parts", bytes.NewReader(content)); err != nil {
		t.Fatalf("Put with follow-up upload URLs: %v", err)
	}
	if fake.urlCalls != 1 {
		t.Fatalf("getUploadUrl calls = %d, want 1", fake.urlCalls)
	}
	reader, err := store.Get(context.Background(), "many-parts", 0, -1)
	if err != nil {
		t.Fatalf("Get uploaded object: %v", err)
	}
	got, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("uploaded content mismatch: %v", err)
	}
}
