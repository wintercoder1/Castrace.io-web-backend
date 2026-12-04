// Package s3 is a small, dependency-free Amazon S3 reader: ListObjectsV2 and GetObject, signed
// with AWS Signature Version 4. It is all ingest needs, and keeps the module free of the AWS SDK.
//
// Credentials are found the way the AWS CLI finds them, in this order:
//
//	AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY (/ AWS_SESSION_TOKEN)
//	the shared files ~/.aws/credentials and ~/.aws/config, profile AWS_PROFILE (default "default")
//	an ECS task role (AWS_CONTAINER_CREDENTIALS_RELATIVE_URI or _FULL_URI)
//	an EC2 instance role (IMDSv2)
//
// AWS_ENDPOINT_URL_S3 (or AWS_ENDPOINT_URL) points it at another S3-compatible endpoint, as with the CLI.
//
// Profiles that use SSO, assumed roles or credential_process are not read directly; export their
// credentials first: eval "$(aws configure export-credentials --profile NAME --format env)".
package s3

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Credentials sign requests.
type Credentials struct {
	AccessKeyID, SecretAccessKey, SessionToken string
	Expires                                    time.Time // zero: does not expire
	Source                                     string    // where they came from, for messages
}

// Client reads one bucket.
type Client struct {
	Bucket   string
	Region   string
	Endpoint string // default https://s3.<region>.amazonaws.com (path-style, so dotted bucket names work)
	HTTP     *http.Client

	mu    sync.Mutex
	creds Credentials
	load  func(context.Context) (Credentials, error)
	now   func() time.Time
}

// Object is one listed key.
type Object struct {
	Key  string
	ETag string
	Size int64
}

// ErrNotFound is returned by Get for a missing key.
var ErrNotFound = errors.New("s3: no such key")

// New makes a client for bucket, finding region and credentials like the AWS CLI does.
func New(bucket string) (*Client, error) {
	prof := profile()
	region := firstNonEmpty(os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION"), sharedValue(configFile(), "profile "+prof, prof, "region"), "us-east-1")
	// Redirects are not followed: S3 answers a request for the wrong region with the bucket's real
	// region, and do() re-signs for it (a followed redirect would also drop the Authorization header).
	hc := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c := &Client{Bucket: bucket, Region: region, HTTP: hc,
		Endpoint: firstNonEmpty(os.Getenv("AWS_ENDPOINT_URL_S3"), os.Getenv("AWS_ENDPOINT_URL"))}
	c.load = func(ctx context.Context) (Credentials, error) { return findCredentials(ctx, prof) }
	return c, nil
}

// ParseURL splits "s3://bucket/some/prefix" into bucket and prefix ("some/prefix/").
func ParseURL(u string) (bucket, prefix string, err error) {
	rest, ok := strings.CutPrefix(u, "s3://")
	if !ok || rest == "" {
		return "", "", fmt.Errorf("not an s3:// URL: %q", u)
	}
	bucket, prefix, _ = strings.Cut(rest, "/")
	if bucket == "" {
		return "", "", fmt.Errorf("no bucket in %q", u)
	}
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		prefix += "/"
	}
	return bucket, prefix, nil
}

// --- requests -----------------------------------------------------------------------------------

func (c *Client) endpoint() string {
	if c.Endpoint != "" {
		return strings.TrimRight(c.Endpoint, "/")
	}
	return "https://s3." + c.region() + ".amazonaws.com"
}

func (c *Client) region() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Region
}

// bucketRegion is the region S3 says the bucket is in, when a request went to the wrong one:
// 301 PermanentRedirect (or 307) with x-amz-bucket-region, or 400 AuthorizationHeaderMalformed
// naming the expected region.
func bucketRegion(res *http.Response) string {
	switch res.StatusCode {
	case http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusBadRequest:
	default:
		return ""
	}
	if r := res.Header.Get("X-Amz-Bucket-Region"); r != "" {
		return r
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
	var e struct{ Code, Region string }
	if xml.Unmarshal(b, &e) == nil && (e.Code == "AuthorizationHeaderMalformed" || e.Code == "PermanentRedirect") {
		return e.Region
	}
	return ""
}

func (c *Client) credentials(ctx context.Context) (Credentials, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if c.creds.AccessKeyID != "" && (c.creds.Expires.IsZero() || now().Add(5*time.Minute).Before(c.creds.Expires)) {
		return c.creds, nil
	}
	if c.load == nil {
		return Credentials{}, errors.New("s3: no credentials")
	}
	cr, err := c.load(ctx)
	if err != nil {
		return Credentials{}, err
	}
	c.creds = cr
	return cr, nil
}

// SetCredentials fixes the credentials (tests, or callers that found them elsewhere).
func (c *Client) SetCredentials(cr Credentials) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.creds, c.load = cr, func(context.Context) (Credentials, error) { return cr, nil }
}

// do sends a signed GET for key with query, retrying network errors and 5xx responses.
func (c *Client) do(ctx context.Context, key string, query url.Values) (*http.Response, error) {
	var last error
	moved := false
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 500 * time.Millisecond):
			}
		}
		cr, err := c.credentials(ctx)
		if err != nil {
			return nil, err
		}
		u := c.endpoint() + "/" + uriEncode(c.Bucket, false)
		if key != "" {
			u += "/" + uriEncode(key, false)
		}
		if q := canonicalQuery(query); q != "" {
			u += "?" + q
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		region := c.region()
		Sign(req, cr, region, "s3", time.Now().UTC())
		res, err := c.HTTP.Do(req)
		if err != nil {
			last = err
			continue
		}
		if r := bucketRegion(res); r != "" && r != region && !moved {
			res.Body.Close()
			c.mu.Lock()
			c.Region = r
			c.mu.Unlock()
			moved, attempt = true, attempt-1 // retry at once, signed for the bucket's region
			continue
		}
		if res.StatusCode >= 500 {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			res.Body.Close()
			last = fmt.Errorf("s3: %s: %s", res.Status, s3Message(b))
			continue
		}
		return res, nil
	}
	return nil, last
}

func s3Message(b []byte) string {
	var e struct{ Code, Message string }
	if xml.Unmarshal(b, &e) == nil && e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return strings.TrimSpace(string(b))
}

func statusError(res *http.Response, what string) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	msg := s3Message(b)
	if res.StatusCode == http.StatusForbidden {
		return fmt.Errorf("s3: %s refused (403 %s). The credentials need s3:ListBucket and s3:GetObject on this prefix", what, msg)
	}
	return fmt.Errorf("s3: %s: %s %s", what, res.Status, msg)
}

// Get returns the object's body and ETag.
func (c *Client) Get(ctx context.Context, key string) ([]byte, string, error) {
	res, err := c.do(ctx, key, nil)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, "", ErrNotFound
	}
	if res.StatusCode != http.StatusOK {
		return nil, "", statusError(res, "get "+key)
	}
	b, err := io.ReadAll(res.Body)
	return b, strings.Trim(res.Header.Get("ETag"), `"`), err
}

type listResult struct {
	Contents []struct {
		Key  string
		ETag string
		Size int64
	}
	CommonPrefixes        []struct{ Prefix string }
	IsTruncated           bool
	NextContinuationToken string
}

// List returns every object under prefix and, when delimiter is set, the "folders" below it.
func (c *Client) List(ctx context.Context, prefix, delimiter string) ([]Object, []string, error) {
	var objs []Object
	var dirs []string
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if delimiter != "" {
			q.Set("delimiter", delimiter)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		res, err := c.do(ctx, "", q)
		if err != nil {
			return nil, nil, err
		}
		if res.StatusCode != http.StatusOK {
			err := statusError(res, "list "+prefix)
			res.Body.Close()
			return nil, nil, err
		}
		var lr listResult
		err = xml.NewDecoder(res.Body).Decode(&lr)
		res.Body.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("s3: list %s: %w", prefix, err)
		}
		for _, o := range lr.Contents {
			objs = append(objs, Object{Key: o.Key, ETag: strings.Trim(o.ETag, `"`), Size: o.Size})
		}
		for _, p := range lr.CommonPrefixes {
			dirs = append(dirs, p.Prefix)
		}
		if !lr.IsTruncated || lr.NextContinuationToken == "" {
			return objs, dirs, nil
		}
		token = lr.NextContinuationToken
	}
}

// --- Signature Version 4 --------------------------------------------------------------------------

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Sign adds AWS Signature Version 4 headers to a request with an empty body.
func Sign(req *http.Request, cr Credentials, region, service string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	day := amzDate[:8]
	req.Header.Set("X-Amz-Date", amzDate)
	if req.Header.Get("X-Amz-Content-Sha256") == "" {
		req.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	}
	if cr.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", cr.SessionToken)
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || strings.HasPrefix(lk, "x-amz-") || lk == "range" || lk == "content-type" || lk == "content-md5" {
			headers[lk] = strings.Join(strings.Fields(strings.Join(v, ",")), " ")
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	canonical := strings.Join([]string{req.Method, path, canonicalQuery(req.URL.Query()), canonHeaders.String(),
		signed, req.Header.Get("X-Amz-Content-Sha256")}, "\n")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256([]byte("AWS4"+cr.SecretAccessKey), day)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)
	key = hmacSHA256(key, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+cr.AccessKeyID+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA256(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

// uriEncode is RFC 3986 encoding as SigV4 wants it: unreserved characters stay, everything else is
// %XX; "/" stays too unless encodeSlash.
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case 'A' <= ch && ch <= 'Z', 'a' <= ch && ch <= 'z', '0' <= ch && ch <= '9', ch == '-', ch == '_', ch == '.', ch == '~':
			b.WriteByte(ch)
		case ch == '/' && !encodeSlash:
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	return strings.Join(parts, "&")
}

// --- credentials ----------------------------------------------------------------------------------

func profile() string {
	return firstNonEmpty(os.Getenv("AWS_PROFILE"), os.Getenv("AWS_DEFAULT_PROFILE"), "default")
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func home(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func credentialsFile() string {
	return home(firstNonEmpty(os.Getenv("AWS_SHARED_CREDENTIALS_FILE"), "~/.aws/credentials"))
}
func configFile() string { return home(firstNonEmpty(os.Getenv("AWS_CONFIG_FILE"), "~/.aws/config")) }

// iniSection reads one [section] of an AWS ini file (missing file or section: empty map).
func iniSection(path string, names ...string) map[string]string {
	f, err := os.Open(path)
	if err != nil {
		return map[string]string{}
	}
	defer f.Close()
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	out := map[string]string{}
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && strings.HasSuffix(line, "]") {
			in = want[strings.TrimSpace(line[1:len(line)-1])]
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && in {
			out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return out
}

func sharedValue(path, section1, section2, key string) string {
	return iniSection(path, section1, section2)[key]
}

func findCredentials(ctx context.Context, prof string) (Credentials, error) {
	if id, secret := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"); id != "" && secret != "" {
		return Credentials{AccessKeyID: id, SecretAccessKey: secret, SessionToken: os.Getenv("AWS_SESSION_TOKEN"), Source: "environment"}, nil
	}
	sec := iniSection(credentialsFile(), prof)
	cfg := iniSection(configFile(), "profile "+prof, prof)
	for k, v := range cfg {
		if _, ok := sec[k]; !ok {
			sec[k] = v
		}
	}
	if sec["aws_access_key_id"] != "" && sec["aws_secret_access_key"] != "" {
		return Credentials{AccessKeyID: sec["aws_access_key_id"], SecretAccessKey: sec["aws_secret_access_key"],
			SessionToken: sec["aws_session_token"], Source: "profile " + prof}, nil
	}
	for _, k := range []string{"sso_session", "sso_start_url", "role_arn", "credential_process", "source_profile"} {
		if sec[k] != "" {
			return Credentials{}, fmt.Errorf("AWS profile %q uses %s, which casttrace doesn't read directly. Run this first:\n"+
				`  eval "$(aws configure export-credentials --profile %s --format env)"`, prof, k, prof)
		}
	}
	if cr, err := containerCredentials(ctx); err == nil {
		return cr, nil
	} else if !errors.Is(err, errNoSource) {
		return Credentials{}, err
	}
	if cr, err := instanceCredentials(ctx); err == nil {
		return cr, nil
	}
	return Credentials{}, fmt.Errorf("no AWS credentials found (environment, profile %q in %s, ECS task role, EC2 instance role)", prof, credentialsFile())
}

var errNoSource = errors.New("not available")

type roleCreds struct {
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string
	Token           string
	Expiration      time.Time
}

func (r roleCreds) creds(source string) Credentials {
	return Credentials{AccessKeyID: r.AccessKeyID, SecretAccessKey: r.SecretAccessKey, SessionToken: r.Token, Expires: r.Expiration, Source: source}
}

func containerCredentials(ctx context.Context) (Credentials, error) {
	u := ""
	if rel := os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); rel != "" {
		u = "http://169.254.170.2" + rel
	} else if full := os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"); full != "" {
		u = full
	} else {
		return Credentials{}, errNoSource
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Credentials{}, err
	}
	if tok := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN"); tok != "" {
		req.Header.Set("Authorization", tok)
	} else if f := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			req.Header.Set("Authorization", strings.TrimSpace(string(b)))
		}
	}
	var rc roleCreds
	if err := getJSON(req, &rc); err != nil {
		return Credentials{}, fmt.Errorf("ECS task credentials: %w", err)
	}
	return rc.creds("ECS task role"), nil
}

func instanceCredentials(ctx context.Context) (Credentials, error) {
	hc := &http.Client{Timeout: 2 * time.Second}
	const base = "http://169.254.169.254/latest"
	treq, _ := http.NewRequestWithContext(ctx, http.MethodPut, base+"/api/token", nil)
	treq.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
	tres, err := hc.Do(treq)
	if err != nil {
		return Credentials{}, err
	}
	tok, _ := io.ReadAll(tres.Body)
	tres.Body.Close()
	if tres.StatusCode != http.StatusOK {
		return Credentials{}, fmt.Errorf("IMDS token: %s", tres.Status)
	}
	get := func(path string) (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err == nil {
			r.Header.Set("X-aws-ec2-metadata-token", string(tok))
		}
		return r, err
	}
	r, err := get("/meta-data/iam/security-credentials/")
	if err != nil {
		return Credentials{}, err
	}
	res, err := hc.Do(r)
	if err != nil {
		return Credentials{}, err
	}
	names, _ := io.ReadAll(res.Body)
	res.Body.Close()
	role := strings.TrimSpace(strings.SplitN(string(names), "\n", 2)[0])
	if res.StatusCode != http.StatusOK || role == "" {
		return Credentials{}, errors.New("no instance role")
	}
	r, err = get("/meta-data/iam/security-credentials/" + role)
	if err != nil {
		return Credentials{}, err
	}
	var rc roleCreds
	if err := getJSONWith(hc, r, &rc); err != nil {
		return Credentials{}, err
	}
	return rc.creds("EC2 instance role " + role), nil
}

func getJSON(req *http.Request, v any) error {
	return getJSONWith(&http.Client{Timeout: 5 * time.Second}, req, v)
}

func getJSONWith(hc *http.Client, req *http.Request, v any) error {
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}
	return json.NewDecoder(res.Body).Decode(v)
}
