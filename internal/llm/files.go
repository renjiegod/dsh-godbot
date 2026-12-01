// DeepSeek Files API client and upload reuse adapted from
// @deepseek-ai/dsh-llm-deepseek 0.2.2-rc.5 (MIT): files-api.ts, file-store.ts,
// upload-index.ts, request-files.ts. See THIRD_PARTY_NOTICES.

package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Files API limits (files-api.ts) and reuse defaults (defaults.ts).
const (
	MinFileExpiry             = time.Hour
	MaxFileExpiry             = 30 * 24 * time.Hour
	MaxFileUploadBytes        = 128 << 20
	DefaultFileExpiry         = 7 * 24 * time.Hour
	DefaultFileRefreshMargin  = time.Hour
	DefaultFileQuotaCleanup   = 100
	DefaultFilesAPITimeout    = 60 * time.Second
	fileIndexVersion          = 1
	filesQuotaPatternExpr     = `(?i)(?:quota|storage|stored files|file count|too many files)`
	filesUploadNamePrefix     = "godbot-image-"
	filesOperationDescription = "DeepSeek Files API"
)

var filesQuota = regexp.MustCompile(filesQuotaPatternExpr)

// FileStore reuses images uploaded through the DeepSeek Files API across requests.
// Uploads are keyed by the endpoint-and-key namespace (a digest; the key itself is
// never stored) and the image bytes, and expire on the provider after Expiry. One
// store may serve several routes. Path, when set, persists the reuse index
// (owner-only) so a restart keeps using live uploads.
type FileStore struct {
	Path          string
	Expiry        time.Duration
	RefreshMargin time.Duration
	QuotaCleanup  int
	Timeout       time.Duration
	// Now is for tests.
	Now func() time.Time

	mu      sync.Mutex
	loaded  bool
	records map[string]fileRecord
}

type fileRecord struct {
	Scope     string `json:"scope"`
	Digest    string `json:"digest"`
	FileID    string `json:"fileId"`
	Bytes     int    `json:"bytes"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (s *FileStore) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *FileStore) expiry() time.Duration {
	if s.Expiry == 0 {
		return DefaultFileExpiry
	}
	return s.Expiry
}

func (s *FileStore) margin() time.Duration {
	if s.RefreshMargin == 0 {
		return DefaultFileRefreshMargin
	}
	return s.RefreshMargin
}

// fileScope is the namespace digest of one endpoint and API key (file-id.ts).
func fileScope(config Config) string {
	sum := sha256.Sum256([]byte(config.BaseURL + "\x00" + config.APIKey))
	return hex.EncodeToString(sum[:])
}

func recordKey(scope, digest string) string { return scope + "\x00" + digest }

func (s *FileStore) load() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.records = map[string]fileRecord{}
	if s.Path == "" {
		return
	}
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return
	}
	var index struct {
		Version int          `json:"version"`
		Records []fileRecord `json:"records"`
	}
	if json.Unmarshal(data, &index) != nil || index.Version != fileIndexVersion {
		return // an unreadable index only costs re-uploads
	}
	for _, record := range index.Records {
		s.records[recordKey(record.Scope, record.Digest)] = record
	}
}

func (s *FileStore) save() {
	if s.Path == "" {
		return
	}
	records := make([]fileRecord, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].CreatedAt < records[j].CreatedAt })
	data, err := json.Marshal(map[string]any{"version": fileIndexVersion, "records": records})
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(s.Path), 0o700) != nil {
		return
	}
	tmp := s.Path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, s.Path)
	}
}

// invalidate forgets mappings the provider rejected as stale.
func (s *FileStore) invalidate(fileIDs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	stale := map[string]bool{}
	for _, id := range fileIDs {
		stale[id] = true
	}
	for key, record := range s.records {
		if stale[record.FileID] {
			delete(s.records, key)
		}
	}
	s.save()
}

// resolve returns a live file id for the image, uploading it when the namespace
// has none that outlives the refresh margin. A storage-quota failure deletes the
// oldest uploads this store made in the namespace and retries once.
func (s *FileStore) resolve(ctx context.Context, config Config, client *http.Client, image Image) (string, error) {
	timeout := s.Timeout
	if timeout == 0 {
		timeout = DefaultFilesAPITimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	sum := sha256.Sum256(image.Data)
	digest := hex.EncodeToString(sum[:])
	scope := fileScope(config)
	key := recordKey(scope, digest)
	s.mu.Lock()
	s.load()
	record, ok := s.records[key]
	s.mu.Unlock()
	now := s.now()
	if ok && time.Unix(record.ExpiresAt, 0).After(now.Add(s.margin())) {
		return record.FileID, nil
	}
	files := FilesClient{Config: config, HTTP: client}
	upload := func() (FileObject, error) {
		return files.Upload(ctx, image.Data, image.MediaType, filesUploadNamePrefix+digest[:16]+extensionOf(image.MediaType), s.expiry())
	}
	file, err := upload()
	if isFilesQuota(err) {
		s.cleanup(ctx, files, scope)
		file, err = upload()
	}
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.records[key] = fileRecord{Scope: scope, Digest: digest, FileID: file.ID, Bytes: file.Bytes, CreatedAt: file.CreatedAt, ExpiresAt: file.ExpiresAt}
	s.save()
	s.mu.Unlock()
	return file.ID, nil
}

// cleanup deletes the oldest uploads this store recorded in the namespace.
func (s *FileStore) cleanup(ctx context.Context, files FilesClient, scope string) {
	batch := s.QuotaCleanup
	if batch <= 0 {
		batch = DefaultFileQuotaCleanup
	}
	s.mu.Lock()
	var owned []fileRecord
	for _, record := range s.records {
		if record.Scope == scope {
			owned = append(owned, record)
		}
	}
	s.mu.Unlock()
	sort.Slice(owned, func(i, j int) bool { return owned[i].CreatedAt < owned[j].CreatedAt })
	if len(owned) > batch {
		owned = owned[:batch]
	}
	var removed []string
	for _, record := range owned {
		if err := files.Delete(ctx, record.FileID); err == nil {
			removed = append(removed, record.FileID)
		}
	}
	s.invalidate(removed)
}

func extensionOf(mediaType string) string {
	switch mediaType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	}
	return ""
}

// FileObject is validated Files API metadata. ExpiresAt is set by Upload only.
type FileObject struct {
	ID        string
	Bytes     int
	CreatedAt int64
	Filename  string
	ExpiresAt int64
}

// FilePage is one page of GET /files.
type FilePage struct {
	Data    []FileObject
	FirstID string
	LastID  string
	HasMore bool
}

// FilesClient talks to the DeepSeek Files API beneath the route's Messages root.
type FilesClient struct {
	Config Config
	HTTP   *http.Client
}

func isFilesQuota(err error) bool {
	failure, ok := err.(*filesError)
	return ok && filesQuota.MatchString(failure.detail)
}

// filesError keeps the provider detail the quota recovery reads.
type filesError struct {
	*Failure
	detail string
}

func (e *filesError) Unwrap() error { return e.Failure }

func (f FilesClient) request(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	root, err := messagesRoot(f.Config.BaseURL)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, root+path, body)
	if err != nil {
		return nil, &Failure{Message: err.Error(), Code: CodeInvalidRequest}
	}
	httpReq.Header.Set("user-agent", f.Config.userAgent())
	f.Config.authorize(httpReq.Header, AuthXAPIKey)
	for name, value := range f.Config.Headers {
		httpReq.Header.Set(name, value)
	}
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	httpReq.Header.Set("anthropic-beta", FilesBeta)
	if contentType != "" {
		httpReq.Header.Set("content-type", contentType)
	}
	client := f.HTTP
	if client == nil {
		client = noRedirects(f.Config.HTTPClient)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, transportFailure(ctx, err)
		}
		return nil, &Failure{Message: filesOperationDescription + " request failed: " + err.Error(), Code: CodeTransport}
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return resp, nil
	}
	raw := readError(resp)
	var envelope struct {
		Error map[string]any `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	message, _ := envelope.Error["message"].(string)
	if message == "" {
		message = fmt.Sprintf("%s error (HTTP %d)", filesOperationDescription, resp.StatusCode)
	}
	code := CodeFilesAPI
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		code = CodeAuth
	case resp.StatusCode == 429:
		code = CodeRateLimit
	case resp.StatusCode >= 500:
		code = CodeServer
	}
	return nil, &filesError{Failure: &Failure{Message: message, Code: code, Status: resp.StatusCode}, detail: providerErrorDetail(raw)}
}

type wireFile struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	MimeType  string `json:"mime_type"`
	SizeBytes *int64 `json:"size_bytes"`
	CreatedAt string `json:"created_at"`
	Filename  string `json:"filename"`
}

func (w wireFile) object(operation string) (FileObject, error) {
	created, err := time.Parse(time.RFC3339Nano, w.CreatedAt)
	if w.ID == "" || w.Type != "file" || w.MimeType == "" || w.SizeBytes == nil || *w.SizeBytes < 0 || err != nil || created.Unix() < 0 || w.Filename == "" {
		return FileObject{}, &Failure{Message: fmt.Sprintf("%s returned an invalid %s response.", filesOperationDescription, operation), Code: CodeInvalidResponse}
	}
	return FileObject{ID: w.ID, Bytes: int(*w.SizeBytes), CreatedAt: created.Unix(), Filename: w.Filename}, nil
}

func decodeFiles(resp *http.Response, operation string, into any) error {
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(into); err != nil {
		return &Failure{Message: fmt.Sprintf("%s returned invalid JSON for %s (HTTP %d).", filesOperationDescription, operation, resp.StatusCode), Code: CodeInvalidResponse, Status: resp.StatusCode}
	}
	return nil
}

// Upload stores one image with an explicit expiry. The reuse deadline is the
// upload's creation time plus the requested lifetime.
func (f FilesClient) Upload(ctx context.Context, data []byte, mediaType, filename string, expiry time.Duration) (FileObject, error) {
	if len(data) > MaxFileUploadBytes {
		return FileObject{}, &Failure{Message: "DeepSeek Files API upload exceeds 128 MiB.", Code: CodeInvalidRequest}
	}
	if expiry < MinFileExpiry || expiry > MaxFileExpiry || expiry%time.Second != 0 {
		return FileObject{}, &Failure{Message: "DeepSeek file expiry must be between 3600 and 2592000 seconds.", Code: CodeInvalidRequest}
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	seconds := strconv.Itoa(int(expiry / time.Second))
	_ = form.WriteField("expires_after[anchor]", "created_at")
	_ = form.WriteField("expires_after[seconds]", seconds)
	part := textproto.MIMEHeader{}
	part.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	part.Set("Content-Type", mediaType)
	writer, err := form.CreatePart(part)
	if err != nil {
		return FileObject{}, &Failure{Message: err.Error(), Code: CodeInvalidRequest}
	}
	_, _ = writer.Write(data)
	_ = form.Close()
	resp, err := f.request(ctx, http.MethodPost, "/files", &body, form.FormDataContentType())
	if err != nil {
		return FileObject{}, err
	}
	var wire wireFile
	if err := decodeFiles(resp, "upload", &wire); err != nil {
		return FileObject{}, err
	}
	file, err := wire.object("upload")
	if err != nil {
		return FileObject{}, err
	}
	file.ExpiresAt = file.CreatedAt + int64(expiry/time.Second)
	return file, nil
}

// List returns one provider-ordered page of files.
func (f FilesClient) List(ctx context.Context, after string, limit int) (FilePage, error) {
	query := url.Values{}
	if after != "" {
		query.Set("after_id", after)
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	resp, err := f.request(ctx, http.MethodGet, "/files?"+query.Encode(), nil, "")
	if err != nil {
		return FilePage{}, err
	}
	var wire struct {
		Data    []wireFile `json:"data"`
		FirstID *string    `json:"first_id"`
		LastID  *string    `json:"last_id"`
		HasMore *bool      `json:"has_more"`
	}
	if err := decodeFiles(resp, "list", &wire); err != nil {
		return FilePage{}, err
	}
	if wire.Data == nil || wire.HasMore == nil {
		return FilePage{}, &Failure{Message: filesOperationDescription + " returned an invalid list response.", Code: CodeInvalidResponse}
	}
	page := FilePage{HasMore: *wire.HasMore}
	if wire.FirstID != nil {
		page.FirstID = *wire.FirstID
	}
	if wire.LastID != nil {
		page.LastID = *wire.LastID
	}
	for _, item := range wire.Data {
		file, err := item.object("list")
		if err != nil {
			return FilePage{}, err
		}
		page.Data = append(page.Data, file)
	}
	return page, nil
}

// Retrieve returns one file's metadata.
func (f FilesClient) Retrieve(ctx context.Context, fileID string) (FileObject, error) {
	resp, err := f.request(ctx, http.MethodGet, "/files/"+url.PathEscape(fileID), nil, "")
	if err != nil {
		return FileObject{}, err
	}
	var wire wireFile
	if err := decodeFiles(resp, "retrieve", &wire); err != nil {
		return FileObject{}, err
	}
	return wire.object("retrieve")
}

// Delete removes one provider file.
func (f FilesClient) Delete(ctx context.Context, fileID string) error {
	resp, err := f.request(ctx, http.MethodDelete, "/files/"+url.PathEscape(fileID), nil, "")
	if err != nil {
		return err
	}
	var wire struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := decodeFiles(resp, "delete", &wire); err != nil {
		return err
	}
	if wire.ID != fileID || wire.Type != "file_deleted" {
		return &Failure{Message: filesOperationDescription + " returned an invalid delete response.", Code: CodeInvalidResponse}
	}
	return nil
}
