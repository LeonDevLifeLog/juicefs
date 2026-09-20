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
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	yun139RootName    = "JuiceFS"
	yun139ObjectsDir  = "objects"
	yun139BucketNum   = 256
	yun139PageSize    = 100
	yun139PartSize    = 100 << 20
	yun139RouteURL    = "https://user-njs.yun.139.com/user/route/qryRoutePolicy"
	yun139MaxPartURLs = 100
)

var errYun139Conflict = errors.New("yun139 object content conflict")

// yun139 is an ObjectStorage adapter for the personal_new 139Yun API. The
// adapter deliberately keeps the remote API behind this type: JuiceFS keys
// remain opaque object keys and are never interpreted as remote paths.
type yun139 struct {
	DefaultObjectStorage
	endpoint      *url.URL
	client        *http.Client
	authorization string
	account       string
	rootID        string
	routeURL      string
	routeAppKey   string
	routeEnabled  bool
	routeLoaded   bool
	partSize      int64
	maxUploads    int
	maxControls   int
	retries       int
	refreshURL    string

	mu         sync.Mutex
	created    bool
	bucketDir  [yun139BucketNum]string
	objects    map[string]yun139RemoteFile
	createMu   sync.Mutex
	uploadSem  chan struct{}
	apiSem     chan struct{}
	refreshMu  sync.Mutex
	routeMu    sync.Mutex
	endpointMu sync.RWMutex
	authMu     sync.RWMutex
}

type yun139RemoteFile struct {
	ID          string `json:"fileId"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	Type        string `json:"type"`
	CreatedAt   string `json:"createdAt"`
	UpdatedAt   string `json:"updatedAt"`
	Hash        string `json:"hash"`
	ContentHash string `json:"contentHash"`
}

type yun139BaseResponse struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type yun139ListResponse struct {
	yun139BaseResponse
	Data struct {
		Items          []yun139RemoteFile `json:"items"`
		NextPageCursor string             `json:"nextPageCursor"`
	} `json:"data"`
}

type yun139CreateResponse struct {
	yun139BaseResponse
	Data struct {
		FileID    string             `json:"fileId"`
		FileName  string             `json:"fileName"`
		PartInfos []yun139UploadPart `json:"partInfos"`
		Exist     bool               `json:"exist"`
		UploadID  string             `json:"uploadId"`
		Item      yun139RemoteFile   `json:"item"`
	} `json:"data"`
}

type yun139UploadURLResponse struct {
	yun139BaseResponse
	Data struct {
		FileID    string             `json:"fileId"`
		UploadID  string             `json:"uploadId"`
		PartInfos []yun139UploadPart `json:"partInfos"`
	} `json:"data"`
}

type yun139DownloadResponse struct {
	yun139BaseResponse
	Data struct {
		URL       string `json:"url"`
		CDNURL    string `json:"cdnUrl"`
		CDNSwitch bool   `json:"cdnSwitch"`
	} `json:"data"`
}

type yun139UploadPart struct {
	PartNumber int    `json:"partNumber"`
	UploadURL  string `json:"uploadUrl"`
}

type yun139RouteResponse struct {
	yun139BaseResponse
	Data struct {
		RoutePolicyList []struct {
			ModName  string `json:"modName"`
			HTTPSURL string `json:"httpsUrl"`
		} `json:"routePolicyList"`
	} `json:"data"`
}

type yun139APIError struct {
	code    string
	message string
}

func (e *yun139APIError) Error() string {
	if e.message != "" {
		return e.message
	}
	return e.code
}

type yun139PartPlan struct {
	PartNumber      int64 `json:"partNumber"`
	PartSize        int64 `json:"partSize"`
	ParallelHashCtx struct {
		PartOffset int64 `json:"partOffset"`
	} `json:"parallelHashCtx"`
}

type yun139HTTPError struct {
	status int
	body   string
}

func (e *yun139HTTPError) Error() string {
	if e.body == "" {
		return fmt.Sprintf("yun139 API returned HTTP %d", e.status)
	}
	return fmt.Sprintf("yun139 API returned HTTP %d: %s", e.status, e.body)
}

func encodeYun139Key(key string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(key))
}

func decodeYun139Key(name string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(name)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func bucketForYun139Key(key string) string {
	sum := sha256.Sum256([]byte(key))
	return strings.ToUpper(hex.EncodeToString(sum[:1]))
}

func bucketIndex(bucket string) int {
	v, _ := strconv.ParseUint(bucket, 16, 8)
	return int(v)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func parseYun139Time(value string) time.Time {
	for _, layout := range []string{
		"2006-01-02T15:04:05.999-07:00",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, value); err == nil {
			return t
		}
	}
	return time.Unix(0, 0)
}

func yun139AuthorizationAccount(authorization string) string {
	authorization = strings.TrimSpace(authorization)
	if len(authorization) >= len("Basic ") && strings.EqualFold(authorization[:len("Basic ")], "Basic ") {
		authorization = strings.TrimSpace(authorization[len("Basic "):])
	}
	decoded, err := base64.StdEncoding.DecodeString(authorization)
	if err != nil {
		return ""
	}
	parts := strings.SplitN(string(decoded), ":", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

func newYun139(endpoint, accessKey, secretKey, token string) (ObjectStorage, error) {
	if endpoint == "" {
		endpoint = "https://yun.139.com"
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid yun139 endpoint %q", endpoint)
	}
	query := u.Query()
	routeEnabled := strings.EqualFold(u.Hostname(), "yun.139.com")
	if apiHost := query.Get("api-host"); apiHost != "" {
		resolved, parseErr := url.Parse(apiHost)
		if parseErr != nil || resolved.Scheme == "" || resolved.Host == "" {
			return nil, fmt.Errorf("invalid yun139 api-host %q", apiHost)
		}
		u.Scheme = resolved.Scheme
		u.Host = resolved.Host
		u.Path = resolved.Path
		routeEnabled = false
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "/" {
		u.Path = ""
	}

	authorization := strings.TrimSpace(token)
	if authorization == "" {
		// secret-key is intentionally treated as a pre-issued Authorization
		// token. Password login is interactive and is not safe for a mount
		// process; callers should provision a refreshed token instead.
		authorization = strings.TrimSpace(secretKey)
	}
	if authorization == "" {
		return nil, errors.New("yun139 requires an Authorization token in --session-token")
	}

	parseInt := func(name string, defaultValue int) int {
		v, err := strconv.Atoi(query.Get(name))
		if err != nil || v <= 0 {
			return defaultValue
		}
		return v
	}
	partSize := int64(yun139PartSize)
	if value := query.Get("upload-part-size"); value != "" {
		if parsed, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil && parsed > 0 {
			partSize = parsed
		}
	}
	rootID := query.Get("root-id")
	if rootID == "" {
		rootID = "/"
	}
	maxUploads := parseInt("max-uploads", 2)
	maxControls := parseInt("max-control-requests", 8)
	retries := parseInt("retry-attempts", 3)
	routeAppKey := strings.TrimSpace(query.Get("route-app-key"))
	if routeAppKey == "" {
		routeAppKey = strings.TrimSpace(accessKey)
	}

	return &yun139{
		endpoint:      u,
		client:        httpClient,
		authorization: authorization,
		account:       yun139AuthorizationAccount(authorization),
		rootID:        rootID,
		routeURL:      yun139RouteURL,
		routeAppKey:   routeAppKey,
		routeEnabled:  routeEnabled,
		partSize:      partSize,
		maxUploads:    maxUploads,
		maxControls:   maxControls,
		retries:       retries,
		refreshURL:    "https://aas.caiyun.feixin.10086.cn:443/tellin/authTokenRefresh.do",
		objects:       make(map[string]yun139RemoteFile),
		uploadSem:     make(chan struct{}, maxUploads),
		apiSem:        make(chan struct{}, maxControls),
	}, nil
}

type yun139RefreshResponse struct {
	Return string `xml:"return"`
	Token  string `xml:"token"`
	Desc   string `xml:"desc"`
}

// refreshAuthorization renews only the documented token form. It deliberately
// does not implement password or cookie login, which would require an
// interactive flow and would be unsafe to trigger from a filesystem mount.
func (s *yun139) refreshAuthorization(ctx context.Context) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.authMu.RLock()
	authorization := s.authorization
	s.authMu.RUnlock()
	authorization = strings.TrimSpace(authorization)
	if len(authorization) >= len("Basic ") && strings.EqualFold(authorization[:len("Basic ")], "Basic ") {
		authorization = strings.TrimSpace(authorization[len("Basic "):])
	}
	decoded, err := base64.StdEncoding.DecodeString(authorization)
	if err != nil {
		return nil
	}
	parts := strings.SplitN(string(decoded), ":", 3)
	if len(parts) != 3 {
		return nil
	}
	tokenParts := strings.Split(parts[2], "|")
	if len(tokenParts) < 4 {
		return nil
	}
	expiresAt, err := strconv.ParseInt(tokenParts[3], 10, 64)
	if err != nil || expiresAt-time.Now().UnixMilli() > 15*24*time.Hour.Milliseconds() {
		return nil
	}
	if expiresAt <= time.Now().UnixMilli() {
		return fmt.Errorf("yun139 Authorization expired and refresh is unavailable")
	}
	body := fmt.Sprintf("<root><token>%s</token><account>%s</account><clienttype>656</clienttype></root>", parts[2], parts[1])
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.refreshURL, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &yun139HTTPError{status: resp.StatusCode}
	}
	var response yun139RefreshResponse
	if err = xml.NewDecoder(resp.Body).Decode(&response); err != nil {
		return err
	}
	if response.Return != "0" || response.Token == "" {
		return fmt.Errorf("yun139 token refresh failed: %s", response.Desc)
	}
	s.authMu.Lock()
	s.authorization = base64.StdEncoding.EncodeToString([]byte(parts[0] + ":" + parts[1] + ":" + response.Token))
	s.authMu.Unlock()
	return nil
}

func (s *yun139) String() string {
	s.endpointMu.RLock()
	defer s.endpointMu.RUnlock()
	return "yun139://" + s.endpoint.Host + s.endpoint.Path
}

func (s *yun139) acquire(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *yun139) release(sem chan struct{}) { <-sem }

func randomYun139String() string {
	var data [12]byte
	if _, err := rand.Read(data[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(data[:])[:16]
}

// yun139EncodeURIComponent follows the JavaScript encodeURIComponent byte
// set used by the service, without importing or copying an external driver.
func yun139EncodeURIComponent(value string) string {
	const hexChars = "0123456789ABCDEF"
	var out strings.Builder
	for _, b := range []byte(value) {
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
			(b >= '0' && b <= '9') || strings.ContainsRune("-_.!~*'()", rune(b)) {
			out.WriteByte(b)
		} else {
			out.WriteByte('%')
			out.WriteByte(hexChars[b>>4])
			out.WriteByte(hexChars[b&15])
		}
	}
	return out.String()
}

func yun139Sign(body, timestamp, random string) string {
	encoded := yun139EncodeURIComponent(body)
	bytes := []byte(encoded)
	sort.Slice(bytes, func(i, j int) bool { return bytes[i] < bytes[j] })
	ordered := base64.StdEncoding.EncodeToString(bytes)
	first := md5.Sum([]byte(ordered))
	second := md5.Sum([]byte(timestamp + ":" + random))
	combined := hex.EncodeToString(first[:]) + hex.EncodeToString(second[:])
	result := md5.Sum([]byte(combined))
	return strings.ToUpper(hex.EncodeToString(result[:]))
}

func (s *yun139) apiURL(endpointPath string) string {
	s.endpointMu.RLock()
	base := strings.TrimRight(s.endpoint.String(), "/")
	s.endpointMu.RUnlock()
	return base + "/" + strings.TrimLeft(endpointPath, "/")
}

func (s *yun139) post(ctx context.Context, endpointPath string, payload any, result any) error {
	return s.postURL(ctx, s.apiURL(endpointPath), payload, result)
}

func (s *yun139) postURL(ctx context.Context, targetURL string, payload any, result any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err = s.acquire(ctx, s.apiSem); err != nil {
		return err
	}
	defer s.release(s.apiSem)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	timestamp := time.Now().Format("2006-01-02 15:04:05")
	random := randomYun139String()
	s.authMu.RLock()
	auth := s.authorization
	s.authMu.RUnlock()
	if !strings.HasPrefix(strings.ToLower(auth), "basic ") {
		auth = "Basic " + auth
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	req.Header.Set("Authorization", auth)
	req.Header.Set("CMS-DEVICE", "default")
	req.Header.Set("mcloud-channel", "1000101")
	req.Header.Set("mcloud-client", "10701")
	req.Header.Set("mcloud-sign", timestamp+","+random+","+yun139Sign(string(body), timestamp, random))
	req.Header.Set("mcloud-version", "7.14.0")
	req.Header.Set("Origin", "https://yun.139.com")
	req.Header.Set("Referer", "https://yun.139.com/w/")
	req.Header.Set("x-DeviceInfo", "||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||")
	req.Header.Set("x-huawei-channelSrc", "10000034")
	req.Header.Set("x-inner-ntwk", "2")
	req.Header.Set("x-m4c-caller", "PC")
	req.Header.Set("x-m4c-src", "10002")
	req.Header.Set("x-SvcType", "1")
	req.Header.Set("Inner-Hcy-Router-Https", "1")
	req.Header.Set("Caller", "web")
	req.Header.Set("Mcloud-Route", "001")
	req.Header.Set("X-Yun-Api-Version", "v1")
	req.Header.Set("X-Yun-App-Channel", "10000034")
	req.Header.Set("X-Yun-Channel-Source", "10000034")
	req.Header.Set("X-Yun-Client-Info", "||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||dW5kZWZpbmVk||")
	req.Header.Set("X-Yun-Module-Type", "100")
	req.Header.Set("X-Yun-Svc-Type", "1")
	if s.routeAppKey != "" {
		req.Header.Set("X-Yun-App-Key", s.routeAppKey)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// Do not attach the raw response to an error. Some gateway responses can
		// echo signed upload/download URLs or authentication-related headers.
		return &yun139HTTPError{status: resp.StatusCode}
	}
	if len(responseBody) > 0 {
		if err = yun139CheckBaseResponse(responseBody); err != nil {
			return err
		}
		if result != nil {
			if err = json.Unmarshal(responseBody, result); err != nil {
				return fmt.Errorf("decode yun139 response: %w", err)
			}
		}
	}
	return nil
}

func yun139CheckBaseResponse(body []byte) error {
	var response yun139BaseResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decode yun139 response status: %w", err)
	}
	if !response.Success && (response.Code != "" || response.Message != "") {
		if response.Message == "" {
			response.Message = response.Code
		}
		return &yun139APIError{code: response.Code, message: response.Message}
	}
	return nil
}

func yun139Transient(err error) bool {
	var httpErr *yun139HTTPError
	return errors.As(err, &httpErr) && (httpErr.status == http.StatusTooManyRequests || httpErr.status >= 500)
}

func yun139RouteFailure(err error) bool {
	var httpErr *yun139HTTPError
	return errors.As(err, &httpErr) && (httpErr.status == http.StatusUnauthorized ||
		httpErr.status == http.StatusForbidden || httpErr.status == http.StatusNotFound)
}

func (s *yun139) refreshRoute(ctx context.Context) error {
	if !s.routeEnabled {
		return nil
	}
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	if s.routeLoaded {
		return nil
	}
	account := s.account
	s.authMu.RLock()
	authorization := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s.authorization, "Basic "), "basic "))
	s.authMu.RUnlock()
	if account == "" {
		account = yun139AuthorizationAccount(authorization)
	}
	payload := map[string]any{
		"userInfo": map[string]any{
			"userType":    1,
			"accountType": 1,
			"accountName": account,
		},
		"modAddrType": 1,
	}
	var response yun139RouteResponse
	if err := s.postURL(ctx, s.routeURL, payload, &response); err != nil {
		return fmt.Errorf("yun139 route discovery failed: %w", err)
	}
	var route string
	for _, policy := range response.Data.RoutePolicyList {
		if policy.ModName == "personal" && policy.HTTPSURL != "" {
			route = policy.HTTPSURL
			break
		}
	}
	if route == "" {
		return errors.New("yun139 route discovery returned no personal route")
	}
	resolved, err := url.Parse(route)
	if err != nil || resolved.Scheme == "" || resolved.Host == "" {
		return fmt.Errorf("yun139 route returned invalid personal URL %q", route)
	}
	resolved.RawQuery = ""
	resolved.Fragment = ""
	resolved.Path = strings.TrimRight(resolved.Path, "/")
	s.endpointMu.Lock()
	s.endpoint = resolved
	s.endpointMu.Unlock()
	s.routeLoaded = true
	return nil
}

func (s *yun139) ensureRoute(ctx context.Context) error {
	if !s.routeEnabled {
		return nil
	}
	s.routeMu.Lock()
	loaded := s.routeLoaded
	s.routeMu.Unlock()
	if loaded {
		return nil
	}
	return s.refreshRoute(ctx)
}

func (s *yun139) postRetry(ctx context.Context, endpointPath string, payload any, result any) error {
	var err error
	refreshed := false
	for attempt := 0; attempt < s.retries; attempt++ {
		err = s.post(ctx, endpointPath, payload, result)
		if err == nil || !yun139Transient(err) {
			if !refreshed && yun139RouteFailure(err) {
				refreshed = true
				if refreshErr := s.refreshAuthorization(ctx); refreshErr == nil {
					if !s.routeEnabled {
						continue
					}
					_ = s.resetRoute()
					if routeErr := s.refreshRoute(ctx); routeErr == nil {
						continue
					}
				}
			}
			return err
		}
		delay := time.Duration(1<<attempt) * 100 * time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return err
}

func (s *yun139) resetRoute() error {
	if !s.routeEnabled {
		return nil
	}
	s.routeMu.Lock()
	s.routeLoaded = false
	s.routeMu.Unlock()
	return nil
}

func (s *yun139) listChildren(ctx context.Context, parentID string) ([]yun139RemoteFile, error) {
	var files []yun139RemoteFile
	cursor := ""
	for {
		var response yun139ListResponse
		payload := map[string]any{
			"imageThumbnailStyleList": []string{"Small", "Large"},
			"orderBy":                 "updated_at",
			"orderDirection":          "DESC",
			"pageInfo": map[string]any{
				"pageCursor": cursor,
				"pageSize":   yun139PageSize,
			},
			"parentFileId": parentID,
		}
		if err := s.postRetry(ctx, "/file/list", payload, &response); err != nil {
			return nil, err
		}
		files = append(files, response.Data.Items...)
		if response.Data.NextPageCursor == "" || response.Data.NextPageCursor == cursor {
			return files, nil
		}
		cursor = response.Data.NextPageCursor
	}
}

func isYun139Folder(file yun139RemoteFile) bool {
	return file.Type == "folder" || file.Type == "directory"
}

func (s *yun139) createDirectory(ctx context.Context, parentID, name string) (string, error) {
	payload := map[string]any{
		"parentFileId":   parentID,
		"name":           name,
		"description":    "",
		"type":           "folder",
		"fileRenameMode": "force_rename",
	}
	var response yun139CreateResponse
	if err := s.postRetry(ctx, "/file/create", payload, &response); err != nil {
		return "", err
	}
	if response.Data.FileID != "" {
		return response.Data.FileID, nil
	}
	if response.Data.Item.ID != "" {
		return response.Data.Item.ID, nil
	}
	files, err := s.listChildren(ctx, parentID)
	if err != nil {
		return "", err
	}
	for _, file := range files {
		if file.Name == name && isYun139Folder(file) {
			return file.ID, nil
		}
	}
	return "", fmt.Errorf("yun139 created directory %q but returned no file ID", name)
}

func (s *yun139) ensureDirectory(ctx context.Context, parentID, name string) (string, error) {
	files, err := s.listChildren(ctx, parentID)
	if err != nil {
		return "", err
	}
	for _, file := range files {
		if file.Name == name {
			if !isYun139Folder(file) {
				return "", fmt.Errorf("yun139 path %q is not a directory", name)
			}
			return file.ID, nil
		}
	}
	return s.createDirectory(ctx, parentID, name)
}

func (s *yun139) Create(ctx context.Context) error {
	s.createMu.Lock()
	defer s.createMu.Unlock()
	if err := s.refreshAuthorization(ctx); err != nil {
		return err
	}
	if err := s.ensureRoute(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	created := s.created
	s.mu.Unlock()
	if created {
		return nil
	}

	rootID, err := s.ensureDirectory(ctx, s.rootID, yun139RootName)
	if err != nil {
		return err
	}
	objectsID, err := s.ensureDirectory(ctx, rootID, yun139ObjectsDir)
	if err != nil {
		return err
	}

	var dirs [yun139BucketNum]string
	for i := 0; i < yun139BucketNum; i++ {
		name := fmt.Sprintf("%02X", i)
		dirs[i], err = s.ensureDirectory(ctx, objectsID, name)
		if err != nil {
			return fmt.Errorf("initialize yun139 bucket %s: %w", name, err)
		}
	}
	s.mu.Lock()
	s.bucketDir = dirs
	s.created = true
	s.mu.Unlock()
	return nil
}

func (s *yun139) bucketDirectory(bucket string) (string, error) {
	idx := bucketIndex(bucket)
	s.mu.Lock()
	defer s.mu.Unlock()
	if idx < 0 || idx >= len(s.bucketDir) || s.bucketDir[idx] == "" {
		return "", fmt.Errorf("yun139 bucket %s is not initialized", bucket)
	}
	return s.bucketDir[idx], nil
}

func (s *yun139) listBucket(ctx context.Context, bucket string) ([]yun139RemoteFile, error) {
	parentID, err := s.bucketDirectory(bucket)
	if err != nil {
		return nil, err
	}
	files, err := s.listChildren(ctx, parentID)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if isYun139Folder(file) {
			continue
		}
		if file.Hash == "" {
			file.Hash = file.ContentHash
		}
		key, decodeErr := decodeYun139Key(file.Name)
		if decodeErr != nil {
			continue
		}
		s.mu.Lock()
		s.objects[key] = file
		s.mu.Unlock()
	}
	return files, nil
}

func (s *yun139) findObject(ctx context.Context, key string) (yun139RemoteFile, error) {
	bucket := bucketForYun139Key(key)
	encoded := encodeYun139Key(key)
	s.mu.Lock()
	file, ok := s.objects[key]
	s.mu.Unlock()
	if ok && file.Name == encoded {
		return file, nil
	}
	files, err := s.listBucket(ctx, bucket)
	if err != nil {
		return yun139RemoteFile{}, err
	}
	for _, file := range files {
		if file.Name == encoded {
			return file, nil
		}
	}
	return yun139RemoteFile{}, os.ErrNotExist
}

func (s *yun139) downloadURL(ctx context.Context, fileID string) (string, error) {
	var response yun139DownloadResponse
	if err := s.postRetry(ctx, "/file/getDownloadUrl", map[string]any{"fileId": fileID}, &response); err != nil {
		return "", err
	}
	if response.Data.CDNSwitch && response.Data.CDNURL != "" {
		return response.Data.CDNURL, nil
	}
	if response.Data.URL == "" {
		return "", errors.New("yun139 returned an empty download URL")
	}
	return response.Data.URL, nil
}

func checkYun139Range(resp *http.Response, off, limit int64) error {
	value := resp.Header.Get("Content-Range")
	parts := strings.SplitN(value, "/", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "bytes ") {
		return fmt.Errorf("yun139 response has invalid Content-Range %q", value)
	}
	span := strings.TrimPrefix(parts[0], "bytes ")
	ends := strings.SplitN(span, "-", 2)
	if len(ends) != 2 {
		return fmt.Errorf("yun139 response has invalid Content-Range %q", value)
	}
	start, err := strconv.ParseInt(ends[0], 10, 64)
	if err != nil || start != off {
		return fmt.Errorf("yun139 response starts at %q, want %d", ends[0], off)
	}
	end, err := strconv.ParseInt(ends[1], 10, 64)
	if err != nil || end < start {
		return fmt.Errorf("yun139 response has invalid range %q", value)
	}
	if limit > 0 && end-start+1 > limit {
		return fmt.Errorf("yun139 response range exceeds requested limit %d", limit)
	}
	if total, totalErr := strconv.ParseInt(parts[1], 10, 64); totalErr != nil || total < end+1 {
		return fmt.Errorf("yun139 response has invalid total size in Content-Range %q", value)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != end-start+1 {
		return fmt.Errorf("yun139 response Content-Length %d differs from Content-Range length %d", resp.ContentLength, end-start+1)
	}
	return nil
}

func (s *yun139) getRemote(ctx context.Context, file yun139RemoteFile, off, limit int64) (io.ReadCloser, error) {
	urlValue, err := s.downloadURL(ctx, file.ID)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, urlValue, nil)
		if reqErr != nil {
			return nil, reqErr
		}
		partial := off > 0 || limit > 0
		if partial {
			req.Header.Set("Range", getRange(off, limit))
		}
		resp, doErr := s.client.Do(req)
		if doErr != nil {
			return nil, doErr
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
			cleanup(resp)
			if attempt == 0 {
				urlValue, err = s.downloadURL(ctx, file.ID)
				if err != nil {
					return nil, err
				}
				continue
			}
			if resp.StatusCode == http.StatusNotFound {
				return nil, os.ErrNotExist
			}
		}
		if partial && resp.StatusCode != http.StatusPartialContent {
			cleanup(resp)
			return nil, fmt.Errorf("yun139 expected HTTP 206 for range request, got %d", resp.StatusCode)
		}
		if !partial && resp.StatusCode != http.StatusOK {
			cleanup(resp)
			return nil, fmt.Errorf("yun139 expected HTTP 200, got %d", resp.StatusCode)
		}
		if partial {
			if err = checkYun139Range(resp, off, limit); err != nil {
				cleanup(resp)
				return nil, err
			}
		}
		return resp.Body, nil
	}
	return nil, errors.New("yun139 download URL remained unavailable")
}

func (s *yun139) Get(ctx context.Context, key string, off, limit int64, getters ...AttrGetter) (io.ReadCloser, error) {
	if err := s.Create(ctx); err != nil {
		return nil, err
	}
	file, err := s.findObject(ctx, key)
	if err != nil {
		return nil, err
	}
	reader, err := s.getRemote(ctx, file, off, limit)
	if !errors.Is(err, os.ErrNotExist) {
		return reader, err
	}
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	file, err = s.findObject(ctx, key)
	if err != nil {
		return nil, err
	}
	return s.getRemote(ctx, file, off, limit)
}

func (s *yun139) Head(ctx context.Context, key string) (Object, error) {
	if err := s.Create(ctx); err != nil {
		return nil, err
	}
	file, err := s.findObject(ctx, key)
	if err != nil {
		return nil, err
	}
	return &obj{key: key, size: file.Size, mtime: parseYun139Time(file.UpdatedAt), isDir: isYun139Folder(file)}, nil
}

func (s *yun139) deleteFile(ctx context.Context, fileID string) error {
	return s.postRetry(ctx, "/recyclebin/batchTrash", map[string]any{"fileIds": []string{fileID}}, nil)
}

func (s *yun139) Delete(ctx context.Context, key string, getters ...AttrGetter) error {
	if err := s.Create(ctx); err != nil {
		return err
	}
	file, err := s.findObject(ctx, key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = s.deleteFile(ctx, file.ID); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}

func (s *yun139) Put(ctx context.Context, key string, in io.Reader, getters ...AttrGetter) error {
	if key == "" {
		return nil
	}
	if err := s.Create(ctx); err != nil {
		return err
	}
	if err := s.acquire(ctx, s.uploadSem); err != nil {
		return err
	}
	defer s.release(s.uploadSem)

	tmp, err := os.CreateTemp("", ".jfs-yun139-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, hasher), in)
	if err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	hashValue := hex.EncodeToString(hasher.Sum(nil))

	if file, findErr := s.findObject(ctx, key); findErr == nil {
		verifyErr := s.verifyExisting(ctx, key, file, size, hashValue)
		if !errors.Is(verifyErr, os.ErrNotExist) {
			return verifyErr
		}
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
	} else if !errors.Is(findErr, os.ErrNotExist) {
		return findErr
	}
	bucketDir, err := s.bucketDirectory(bucketForYun139Key(key))
	if err != nil {
		return err
	}

	partCount := (size + s.partSize - 1) / s.partSize
	if partCount == 0 {
		partCount = 1
	}
	parts := make([]yun139PartPlan, 0, partCount)
	for i := int64(0); i < partCount; i++ {
		offset := i * s.partSize
		partSize := s.partSize
		if remaining := size - offset; remaining < partSize {
			partSize = remaining
		}
		parts = append(parts, yun139PartPlan{PartNumber: i + 1, PartSize: partSize, ParallelHashCtx: struct {
			PartOffset int64 `json:"partOffset"`
		}{PartOffset: offset}})
	}
	payload := map[string]any{
		"contentHash":          hashValue,
		"contentHashAlgorithm": "SHA256",
		"contentType":          "application/octet-stream",
		"parallelUpload":       false,
		"partInfos":            parts[:minInt(len(parts), yun139MaxPartURLs)],
		"size":                 size,
		"parentFileId":         bucketDir,
		"name":                 encodeYun139Key(key),
		"type":                 "file",
		"fileRenameMode":       "auto_rename",
	}
	var response yun139CreateResponse
	if err = s.postRetry(ctx, "/file/create", payload, &response); err != nil {
		if verifyErr := s.verifyKey(ctx, key, size, hashValue); verifyErr == nil {
			return nil
		}
		return err
	}
	if response.Data.Exist {
		return s.verifyKey(ctx, key, size, hashValue)
	}
	if response.Data.FileName != "" && response.Data.FileName != encodeYun139Key(key) {
		if response.Data.FileID != "" {
			_ = s.deleteFile(ctx, response.Data.FileID)
		}
		return fmt.Errorf("%w: yun139 renamed canonical object to %q", errYun139Conflict, response.Data.FileName)
	}
	if response.Data.FileID == "" || response.Data.UploadID == "" || len(response.Data.PartInfos) == 0 {
		return errors.New("yun139 create response has no upload task")
	}
	initialParts := parts[:minInt(len(parts), yun139MaxPartURLs)]
	if err = s.uploadParts(ctx, tmpName, size, response.Data.PartInfos, response.Data.FileID, response.Data.UploadID, initialParts); err != nil {
		if verifyErr := s.verifyKey(ctx, key, size, hashValue); verifyErr == nil {
			return nil
		}
		return err
	}
	for offset := len(initialParts); offset < len(parts); offset += yun139MaxPartURLs {
		end := minInt(offset+yun139MaxPartURLs, len(parts))
		var uploadResponse yun139UploadURLResponse
		request := map[string]any{
			"fileId":    response.Data.FileID,
			"uploadId":  response.Data.UploadID,
			"partInfos": parts[offset:end],
			"commonAccountInfo": map[string]any{
				"account":     s.account,
				"accountType": 1,
			},
		}
		if err = s.postRetry(ctx, "/file/getUploadUrl", request, &uploadResponse); err != nil {
			if verifyErr := s.verifyKey(ctx, key, size, hashValue); verifyErr == nil {
				return nil
			}
			return err
		}
		if err = s.uploadParts(ctx, tmpName, size, uploadResponse.Data.PartInfos, response.Data.FileID, response.Data.UploadID, parts[offset:end]); err != nil {
			if verifyErr := s.verifyKey(ctx, key, size, hashValue); verifyErr == nil {
				return nil
			}
			return err
		}
	}
	complete := map[string]any{
		"contentHash":          hashValue,
		"contentHashAlgorithm": "SHA256",
		"fileId":               response.Data.FileID,
		"uploadId":             response.Data.UploadID,
	}
	if err = s.postRetry(ctx, "/file/complete", complete, nil); err != nil {
		if verifyErr := s.verifyKey(ctx, key, size, hashValue); verifyErr == nil {
			return nil
		}
		return err
	}
	return s.verifyKey(ctx, key, size, hashValue)
}

func (s *yun139) uploadParts(ctx context.Context, filename string, size int64, uploadParts []yun139UploadPart, fileID, uploadID string, partInfos []yun139PartPlan) error {
	byNumber := make(map[int]yun139UploadPart, len(uploadParts))
	for _, part := range uploadParts {
		byNumber[part.PartNumber] = part
	}
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	workers := s.maxUploads
	if workers < 1 {
		workers = 1
	}
	if workers > len(partInfos) {
		workers = len(partInfos)
	}
	type uploadJob struct {
		part yun139UploadPart
		info yun139PartPlan
	}
	jobs := make(chan uploadJob)
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	worker := func() {
		defer wg.Done()
		for job := range jobs {
			reader := io.NewSectionReader(file, job.info.ParallelHashCtx.PartOffset, job.info.PartSize)
			if uploadErr := s.uploadPart(ctx, job.part.UploadURL, reader, job.info.PartSize); uploadErr != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("upload yun139 part %d of %d: %w", job.info.PartNumber, size, uploadErr)
				}
				errMu.Unlock()
			}
		}
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go worker()
	}
	for _, info := range partInfos {
		partNumber := int(info.PartNumber)
		part, ok := byNumber[partNumber]
		if !ok || part.UploadURL == "" {
			close(jobs)
			wg.Wait()
			return fmt.Errorf("yun139 upload task has no URL for part %d", partNumber)
		}
		select {
		case jobs <- uploadJob{part: part, info: info}:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	_ = fileID
	_ = uploadID
	return nil
}

func (s *yun139) uploadPart(ctx context.Context, uploadURL string, body io.Reader, size int64) error {
	seeker, ok := body.(io.Seeker)
	if !ok {
		return errors.New("yun139 upload body must be seekable for retries")
	}
	var lastErr error
	for attempt := 0; attempt < s.retries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, body)
		if err != nil {
			return err
		}
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, doErr := s.client.Do(req)
		if doErr != nil {
			lastErr = doErr
		} else {
			_, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			} else {
				lastErr = &yun139HTTPError{status: resp.StatusCode}
			}
		}
		if !yun139Transient(lastErr) {
			return lastErr
		}
		if _, err = seeker.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}
	return lastErr
}

func (s *yun139) verifyKey(ctx context.Context, key string, size int64, hashValue string) error {
	file, err := s.findObject(ctx, key)
	if err != nil {
		return err
	}
	return s.verifyExisting(ctx, key, file, size, hashValue)
}

func (s *yun139) verifyExisting(ctx context.Context, key string, file yun139RemoteFile, size int64, hashValue string) error {
	if file.Size != size {
		return fmt.Errorf("%w: key %q has size %d, want %d", errYun139Conflict, key, file.Size, size)
	}
	if file.Hash != "" && !strings.EqualFold(file.Hash, hashValue) {
		return fmt.Errorf("%w: key %q has hash %s, want %s", errYun139Conflict, key, file.Hash, hashValue)
	}
	reader, err := s.getRemote(ctx, file, 0, -1)
	if err != nil {
		return err
	}
	defer reader.Close()
	hasher := sha256.New()
	if _, err = io.Copy(hasher, reader); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(hasher.Sum(nil)), hashValue) {
		return fmt.Errorf("%w: key %q content hash differs", errYun139Conflict, key)
	}
	return nil
}

func (s *yun139) allObjects(ctx context.Context) ([]Object, error) {
	results := make([][]Object, yun139BucketNum)
	jobs := make(chan int)
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	workers := s.maxControls
	if workers > yun139BucketNum {
		workers = yun139BucketNum
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				files, err := s.listBucket(ctx, fmt.Sprintf("%02X", index))
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					continue
				}
				for _, file := range files {
					if isYun139Folder(file) {
						continue
					}
					key, err := decodeYun139Key(file.Name)
					if err != nil {
						continue
					}
					results[index] = append(results[index], &obj{key: key, size: file.Size, mtime: parseYun139Time(file.UpdatedAt)})
				}
			}
		}()
	}
	for i := 0; i < yun139BucketNum; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return nil, ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	var objects []Object
	for _, bucketObjects := range results {
		objects = append(objects, bucketObjects...)
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key() < objects[j].Key() })
	return objects, nil
}

func (s *yun139) List(ctx context.Context, prefix, startAfter, token, delimiter string, limit int64, followLink bool) ([]Object, bool, string, error) {
	if err := s.Create(ctx); err != nil {
		return nil, false, "", err
	}
	objects, err := s.allObjects(ctx)
	if err != nil {
		return nil, false, "", err
	}
	marker := token
	if marker == "" {
		marker = startAfter
	}
	result := make([]Object, 0)
	seenDirs := make(map[string]struct{})
	lastScanned := ""
	for index, object := range objects {
		key := object.Key()
		if key <= marker || !strings.HasPrefix(key, prefix) {
			continue
		}
		lastScanned = key
		if delimiter != "" {
			remainder := strings.TrimPrefix(key, prefix)
			if index := strings.Index(remainder, delimiter); index >= 0 {
				dirKey := prefix + remainder[:index+len(delimiter)]
				if _, seen := seenDirs[dirKey]; seen {
					continue
				}
				seenDirs[dirKey] = struct{}{}
				result = append(result, &obj{key: dirKey, isDir: true})
			} else {
				result = append(result, object)
			}
		} else {
			result = append(result, object)
		}
		if limit > 0 && int64(len(result)) >= limit {
			hasMore := false
			for _, next := range objects[index+1:] {
				if next.Key() > marker && strings.HasPrefix(next.Key(), prefix) {
					hasMore = true
					break
				}
			}
			if hasMore {
				return result, true, lastScanned, nil
			}
			return result, false, "", nil
		}
	}
	return result, false, "", nil
}

func (s *yun139) ListAll(ctx context.Context, prefix, marker string, followLink bool) (<-chan Object, error) {
	if err := s.Create(ctx); err != nil {
		return nil, err
	}
	objects, err := s.allObjects(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan Object)
	go func() {
		defer close(out)
		for _, object := range objects {
			if object.Key() <= marker || !strings.HasPrefix(object.Key(), prefix) {
				continue
			}
			select {
			case out <- object:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

var _ ObjectStorage = (*yun139)(nil)

func init() {
	Register("yun139", newYun139)
}
