package s3

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The worked examples from the AWS documentation ("Signature Calculations for the Authorization
// Header: Transferring Payload in a Single Chunk").
var docCreds = Credentials{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
var docTime = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

func sigOf(h string) string { _, sig, _ := strings.Cut(h, "Signature="); return sig }

func TestSignGetObjectExample(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	Sign(req, docCreds, "us-east-1", "s3", docTime)
	if got := sigOf(req.Header.Get("Authorization")); got != "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41" {
		t.Errorf("signature %s\n%s", got, req.Header.Get("Authorization"))
	}
	if !strings.Contains(req.Header.Get("Authorization"), "SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,") {
		t.Errorf("signed headers: %s", req.Header.Get("Authorization"))
	}
}

func TestSignListObjectsExample(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	Sign(req, docCreds, "us-east-1", "s3", docTime)
	if got := sigOf(req.Header.Get("Authorization")); got != "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7" {
		t.Errorf("signature %s", got)
	}
}

func TestEncodingAndURLs(t *testing.T) {
	if got := uriEncode("casttrace/PodcastData/Show Name/a+b(1)~.json", false); got != "casttrace/PodcastData/Show%20Name/a%2Bb%281%29~.json" {
		t.Error(got)
	}
	if got := uriEncode("a/b", true); got != "a%2Fb" {
		t.Error(got)
	}
	b, p, err := ParseURL("s3://casttrace.io-bucket/casttrace/PodcastData/")
	if err != nil || b != "casttrace.io-bucket" || p != "casttrace/PodcastData/" {
		t.Error(b, p, err)
	}
	if b, p, _ = ParseURL("s3://bkt"); b != "bkt" || p != "" {
		t.Error(b, p)
	}
	for _, bad := range []string{"/local/path", "s3://", "s3:///x"} {
		if _, _, err := ParseURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// fakeS3 is a path-style S3 that checks every signature by recomputing it.
type fakeS3 struct {
	t       *testing.T
	bucket  string
	creds   Credentials
	mu      sync.Mutex
	objects map[string]string
	gets    []string
	fail    int // answer this many requests with 503 first
	pageMax int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Re-sign a copy with the same time and compare signatures.
	when, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	check, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for _, h := range []string{"X-Amz-Content-Sha256", "X-Amz-Security-Token", "Range"} {
		if v := r.Header.Get(h); v != "" {
			check.Header.Set(h, v)
		}
	}
	Sign(check, f.creds, "us-east-1", "s3", when)
	if err != nil || check.Header.Get("Authorization") != r.Header.Get("Authorization") {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<Error><Code>SignatureDoesNotMatch</Code><Message>bad signature</Message></Error>")
		return
	}
	if f.fail > 0 {
		f.fail--
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, "<Error><Code>SlowDown</Code><Message>try later</Message></Error>")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	if bucket != f.bucket {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if key == "" && r.URL.Query().Get("list-type") == "2" {
		f.list(w, r)
		return
	}
	body, ok := f.objects[key]
	f.gets = append(f.gets, key)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<Error><Code>NoSuchKey</Code><Message>no</Message></Error>")
		return
	}
	w.Header().Set("ETag", `"`+etag(body)+`"`)
	fmt.Fprint(w, body)
}

func etag(body string) string { return fmt.Sprintf("%x", len(body)*7919+int(body[0])) }

func (f *fakeS3) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix, delim, after := q.Get("prefix"), q.Get("delimiter"), q.Get("continuation-token")
	keys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	type obj struct {
		Key  string
		ETag string
		Size int64
	}
	var res struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		Contents              []obj
		CommonPrefixes        []struct{ Prefix string }
		IsTruncated           bool
		NextContinuationToken string `xml:",omitempty"`
	}
	seen := map[string]bool{}
	n := 0
	max := f.pageMax
	if max == 0 {
		max = 1000
	}
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) || k <= after {
			continue
		}
		if n == max {
			res.IsTruncated, res.NextContinuationToken = true, after
			break
		}
		rest := k[len(prefix):]
		if delim != "" && strings.Contains(rest, delim) {
			p := prefix + rest[:strings.Index(rest, delim)+1]
			if !seen[p] {
				seen[p] = true
				res.CommonPrefixes = append(res.CommonPrefixes, struct{ Prefix string }{p})
			}
			after = k
			continue
		}
		res.Contents = append(res.Contents, obj{k, `"` + etag(f.objects[k]) + `"`, int64(len(f.objects[k]))})
		after = k
		n++
	}
	w.Header().Set("Content-Type", "application/xml")
	xml.NewEncoder(w).Encode(res)
}

func newFake(t *testing.T, objects map[string]string) (*fakeS3, *Client) {
	f := &fakeS3{t: t, bucket: "casttrace.io-bucket", objects: objects,
		creds: Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret", SessionToken: "tok"}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := &Client{Bucket: f.bucket, Region: "us-east-1", Endpoint: srv.URL, HTTP: srv.Client()}
	c.SetCredentials(f.creds)
	return f, c
}

func TestListGetAndRetries(t *testing.T) {
	objs := map[string]string{"casttrace/PodcastData/A Show/catalog_all.json": "{}"}
	for i := 0; i < 2500; i++ {
		objs["casttrace/PodcastData/All_In/audio_pipeline/metadata/"+fmt.Sprintf("%04d", i)+".json"] = "x" + strconv.Itoa(i)
	}
	f, c := newFake(t, objs)
	ctx := context.Background()
	_, dirs, err := c.List(ctx, "casttrace/PodcastData/", "/")
	if err != nil || strings.Join(dirs, ",") != "casttrace/PodcastData/A Show/,casttrace/PodcastData/All_In/" {
		t.Fatalf("dirs %v %v", dirs, err)
	}
	all, _, err := c.List(ctx, "casttrace/PodcastData/All_In/audio_pipeline/metadata/", "")
	if err != nil || len(all) != 2500 || all[2499].Key != "casttrace/PodcastData/All_In/audio_pipeline/metadata/2499.json" {
		t.Fatalf("paged list: %d %v", len(all), err)
	}
	if all[0].ETag != etag("x0") || all[0].Size != 2 {
		t.Errorf("object %+v", all[0])
	}
	f.fail = 2 // two 503s, then success
	body, tag, err := c.Get(ctx, "casttrace/PodcastData/A Show/catalog_all.json")
	if err != nil || string(body) != "{}" || tag != etag("{}") {
		t.Fatalf("get %q %q %v", body, tag, err)
	}
	if _, _, err := c.Get(ctx, "casttrace/PodcastData/missing.json"); err != ErrNotFound {
		t.Errorf("missing: %v", err)
	}
	c.SetCredentials(Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "wrong"})
	if _, _, err := c.Get(ctx, "casttrace/PodcastData/A Show/catalog_all.json"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("bad key: %v", err)
	}
}

func TestCredentialsFromSharedFiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "credentials"), []byte("[default]\naws_access_key_id = AKIDDEFAULT\naws_secret_access_key = s1\n\n[admin]\naws_access_key_id=AKIDADMIN\naws_secret_access_key=s2\naws_session_token=t2\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "config"), []byte("[default]\nregion = us-east-1\n[profile admin]\nregion = eu-west-1\n[profile sso]\nsso_session = corp\n"), 0o600)
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	ctx := context.Background()

	t.Setenv("AWS_PROFILE", "")
	cr, err := findCredentials(ctx, profile())
	if err != nil || cr.AccessKeyID != "AKIDDEFAULT" || cr.Source != "profile default" {
		t.Errorf("default: %+v %v", cr, err)
	}
	t.Setenv("AWS_PROFILE", "admin")
	c, _ := New("b")
	if c.Region != "eu-west-1" {
		t.Errorf("region %s", c.Region)
	}
	if cr, err = c.credentials(ctx); err != nil || cr.AccessKeyID != "AKIDADMIN" || cr.SessionToken != "t2" {
		t.Errorf("admin: %+v %v", cr, err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s3")
	if cr, _ = findCredentials(ctx, "admin"); cr.AccessKeyID != "AKIDENV" {
		t.Errorf("environment wins: %+v", cr)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	if _, err = findCredentials(ctx, "sso"); err == nil || !strings.Contains(err.Error(), "aws configure export-credentials --profile sso") {
		t.Errorf("sso: %v", err)
	}
}

func TestContainerCredentialsAndRefresh(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "task-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"AccessKeyId":"ASIA%d","SecretAccessKey":"s","Token":"t","Expiration":%q}`,
			calls, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	defer srv.Close()
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL+"/creds")
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "task-token")
	c, _ := New("b")
	now := time.Now()
	c.now = func() time.Time { return now }
	cr, err := c.credentials(context.Background())
	if err != nil || cr.AccessKeyID != "ASIA1" || cr.Source != "ECS task role" {
		t.Fatalf("%+v %v", cr, err)
	}
	c.credentials(context.Background())
	if calls != 1 {
		t.Errorf("cached credentials fetched again: %d", calls)
	}
	now = now.Add(58 * time.Minute) // within 5 minutes of expiry: refresh
	if cr, _ = c.credentials(context.Background()); cr.AccessKeyID != "ASIA2" {
		t.Errorf("not refreshed: %+v", cr)
	}
}

func TestFollowsTheBucketRegion(t *testing.T) {
	for _, style := range []string{"301 header", "400 xml"} {
		t.Run(style, func(t *testing.T) {
			var regions []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, scope, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=AKIDTEST/")
				region := strings.Split(scope, "/")[1]
				regions = append(regions, region)
				if region != "us-east-2" {
					if style == "301 header" {
						w.Header().Set("X-Amz-Bucket-Region", "us-east-2")
						w.WriteHeader(http.StatusMovedPermanently)
						fmt.Fprint(w, "<Error><Code>PermanentRedirect</Code><Message>use the right endpoint</Message></Error>")
					} else {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, "<Error><Code>AuthorizationHeaderMalformed</Code><Message>the region 'us-east-1' is wrong; expecting 'us-east-2'</Message><Region>us-east-2</Region></Error>")
					}
					return
				}
				w.Header().Set("ETag", `"abc"`)
				fmt.Fprint(w, "hello")
			}))
			defer srv.Close()
			c := &Client{Bucket: "casttrace.io-bucket", Region: "us-east-1", Endpoint: srv.URL, HTTP: srv.Client()}
			c.SetCredentials(Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "x"})
			b, _, err := c.Get(context.Background(), "k")
			if err != nil || string(b) != "hello" || strings.Join(regions, ",") != "us-east-1,us-east-2" {
				t.Fatalf("%q %v %v", b, err, regions)
			}
			c.Get(context.Background(), "k") // later requests go straight to the right region
			if strings.Join(regions, ",") != "us-east-1,us-east-2,us-east-2" || c.region() != "us-east-2" {
				t.Errorf("%v", regions)
			}
		})
	}
	c := &Client{Bucket: "b", Region: "us-east-2"}
	if c.endpoint() != "https://s3.us-east-2.amazonaws.com" {
		t.Error(c.endpoint())
	}
	if c, _ := New("b"); c.HTTP.CheckRedirect == nil {
		t.Error("redirects must not be followed")
	}
}
