package knowledge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"
)

// s3_test.go exercises the SigV4 client against a captured fake endpoint:
// request shape (path-style URL, signed headers, canonical query encoding)
// and ListObjectsV2 continuation-token pagination.

var fixedNow = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

const (
	tstAccessKey = "AKTESTKEY"
	tstSecretKey = "SECRETTESTKEY"
	tstRegion    = "us-east-1"
	emptyHash    = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// sigFor recomputes the SigV4 signature the way the AWS spec requires, for
// the request the test captured.
func sigFor(t *testing.T, secretKey, region string, now time.Time, method, path, rawQuery, host, payloadHash string) string {
	t.Helper()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	canonicalQuery := ""
	if rawQuery != "" {
		qv, err := url.ParseQuery(rawQuery)
		if err != nil {
			t.Fatalf("parse query %q: %v", rawQuery, err)
		}
		keys := make([]string, 0, len(qv))
		for k := range qv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(qv))
		for _, k := range keys {
			for _, v := range qv[k] {
				parts = append(parts, awsURIEncode(k, false)+"="+awsURIEncode(v, false))
			}
		}
		canonicalQuery = strings.Join(parts, "&")
	}
	canonicalHeaders := "host:" + host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := method + "\n" + path + "\n" + canonicalQuery + "\n" + canonicalHeaders + "\n" + signedHeaders + "\n" + payloadHash
	scope := dateStamp + "/" + region + "/s3/aws4_request"
	crHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(crHash[:])

	kDate := hmac.New(sha256.New, []byte("AWS4"+secretKey))
	kDate.Write([]byte(dateStamp))
	kRegion := hmac.New(sha256.New, kDate.Sum(nil))
	kRegion.Write([]byte(region))
	kService := hmac.New(sha256.New, kRegion.Sum(nil))
	kService.Write([]byte("s3"))
	kSigning := hmac.New(sha256.New, kService.Sum(nil))
	kSigning.Write([]byte("aws4_request"))
	mac := hmac.New(sha256.New, kSigning.Sum(nil))
	mac.Write([]byte(stringToSign))
	return hex.EncodeToString(mac.Sum(nil))
}

// TestS3StoreGetObjectRequestShape pins the wire shape of one GetObject:
// path-style URL with percent-encoded segments, the three signed headers,
// and the SigV4 Authorization computed with the fixed clock.
func TestS3StoreGetObjectRequestShape(t *testing.T) {
	var gotPath, gotAuth, gotAmzDate, gotSHA, gotHost string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath() // wire form: percent-encoded segments
		gotHost = r.Host
		gotAuth = r.Header.Get("Authorization")
		gotAmzDate = r.Header.Get("X-Amz-Date")
		gotSHA = r.Header.Get("X-Amz-Content-Sha256")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("# Body\nhello"))
	}))
	defer server.Close()

	store, err := NewS3Store(S3Config{
		Endpoint:  server.URL,
		AccessKey: tstAccessKey,
		SecretKey: tstSecretKey,
		Bucket:    "agentteams-storage",
		Region:    tstRegion,
		Now:       func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	body, err := store.GetObject(context.Background(), "agents/w1/memory/day one.md")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if string(body) != "# Body\nhello" {
		t.Fatalf("body = %q", string(body))
	}
	if gotPath != "/agentteams-storage/agents/w1/memory/day%20one.md" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAmzDate != "20261209T000000Z" {
		t.Fatalf("x-amz-date = %q", gotAmzDate)
	}
	if gotSHA != emptyHash {
		t.Fatalf("x-amz-content-sha256 = %q", gotSHA)
	}
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	if gotHost != u.Host {
		t.Fatalf("host = %q want %q", gotHost, u.Host)
	}
	sign := sigFor(t, tstSecretKey, tstRegion, fixedNow, http.MethodGet, "/agentteams-storage/agents/w1/memory/day%20one.md", "", u.Host, emptyHash)
	want := "AWS4-HMAC-SHA256 Credential=" + tstAccessKey + "/20261209/" + tstRegion + "/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + sign
	if gotAuth != want {
		t.Fatalf("authorization =\n got %q\nwant %q", gotAuth, want)
	}
}

// TestS3StoreListObjectsPagination verifies the ListObjectsV2 page loop:
// two pages joined via continuation-token, objects merged in order.
func TestS3StoreListObjectsPagination(t *testing.T) {
	page1 := `<?xml version="1.0"?><ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>tok-2</NextContinuationToken><Contents><Key>agents/w1/memory/a.md</Key><Size>10</Size><LastModified>2026-11-17T08:00:00Z</LastModified><ETag>"1"</ETag></Contents><Contents><Key>agents/w1/memory/b.md</Key><Size>11</Size><LastModified>2026-11-17T09:00:00Z</LastModified><ETag>"2"</ETag></Contents></ListBucketResult>`
	page2 := `<?xml version="1.0"?><ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>agents/w1/digest/w.md</Key><Size>20</Size><LastModified>2026-11-18T10:00:00Z</LastModified><ETag>"3"</ETag></Contents></ListBucketResult>`
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qv := r.URL.Query()
		calls = append(calls, "prefix="+qv.Get("prefix")+"|max-keys="+qv.Get("max-keys")+"|list-type="+qv.Get("list-type")+"|token="+qv.Get("continuation-token"))
		w.WriteHeader(http.StatusOK)
		switch len(calls) {
		case 1:
			_, _ = w.Write([]byte(page1))
		default:
			_, _ = w.Write([]byte(page2))
		}
	}))
	defer server.Close()

	store, err := NewS3Store(S3Config{Endpoint: server.URL, AccessKey: tstAccessKey, SecretKey: tstSecretKey, Bucket: "b", Region: tstRegion, Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	objects, err := store.ListObjects(context.Background(), "agents/w1/")
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(objects) != 3 {
		t.Fatalf("objects = %d, want 3: %+v", len(objects), objects)
	}
	if objects[0].Key != "agents/w1/memory/a.md" || objects[2].Key != "agents/w1/digest/w.md" {
		t.Fatalf("keys out of order: %+v", objects)
	}
	if !objects[0].LastModified.Equal(time.Date(2026, 11, 17, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("lastmodified = %v", objects[0].LastModified)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2: %v", len(calls), calls)
	}
	if calls[0] != "prefix=agents/w1/|max-keys=1000|list-type=2|token=" {
		t.Fatalf("first call = %q", calls[0])
	}
	if calls[1] != "prefix=agents/w1/|max-keys=1000|list-type=2|token=tok-2" {
		t.Fatalf("second call = %q", calls[1])
	}
}

// TestS3StoreGetObjectError surfaces S3 error XML (code + message).
func TestS3StoreGetObjectError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`))
	}))
	defer server.Close()
	store, err := NewS3Store(S3Config{Endpoint: server.URL, AccessKey: tstAccessKey, SecretKey: tstSecretKey, Bucket: "b", Region: tstRegion, Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	_, err = store.GetObject(context.Background(), "missing.md")
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !strings.Contains(err.Error(), "NoSuchKey") || !strings.Contains(err.Error(), "The specified key does not exist.") {
		t.Fatalf("error = %v", err)
	}
}

// TestS3StoreNewValidation rejects empty endpoint/bucket and malformed URLs.
func TestS3StoreNewValidation(t *testing.T) {
	if _, err := NewS3Store(S3Config{Bucket: "b"}); err == nil {
		t.Fatal("empty endpoint accepted")
	}
	if _, err := NewS3Store(S3Config{Endpoint: "http://ep"}); err == nil {
		t.Fatal("empty bucket accepted")
	}
	if _, err := NewS3Store(S3Config{Endpoint: "not a url", Bucket: "b"}); err == nil {
		t.Fatal("invalid endpoint accepted")
	}
}

// TestS3StorePutObjectRequestShape pins the wire shape of one PutObject
// (the memory export worker's blob write): PUT path-style URL, the payload
// hash in x-amz-content-sha256, and the SigV4 signature over the payload —
// verified by recomputing it with the fixed clock.
func TestS3StorePutObjectRequestShape(t *testing.T) {
	content := []byte(`{"anchor":"human:h1","entries":[]}`)
	contentSum := sha256.Sum256(content)
	contentHex := hex.EncodeToString(contentSum[:])

	var gotMethod, gotPath, gotAuth, gotSHA string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.EscapedPath()
		gotAuth = r.Header.Get("Authorization")
		gotSHA = r.Header.Get("X-Amz-Content-Sha256")
		gotBody = make([]byte, 0, len(content))
		buf := make([]byte, len(content))
		n, _ := r.Body.Read(buf)
		gotBody = append(gotBody, buf[:n]...)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	store, err := NewS3Store(S3Config{
		Endpoint:  server.URL,
		AccessKey: tstAccessKey,
		SecretKey: tstSecretKey,
		Bucket:    "agentteams-storage",
		Region:    tstRegion,
		Now:       func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	if err := store.PutObject(context.Background(), "memory-exports/human/h1/x.json", content); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if gotMethod != http.MethodPut {
		t.Fatalf("method = %q, want PUT", gotMethod)
	}
	if gotPath != "/agentteams-storage/memory-exports/human/h1/x.json" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotSHA != contentHex {
		t.Fatalf("x-amz-content-sha256 = %q, want %q", gotSHA, contentHex)
	}
	if string(gotBody) != string(content) {
		t.Fatalf("stored body = %q", string(gotBody))
	}
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	sign := sigFor(t, tstSecretKey, tstRegion, fixedNow, http.MethodPut, "/agentteams-storage/memory-exports/human/h1/x.json", "", u.Host, contentHex)
	want := "AWS4-HMAC-SHA256 Credential=" + tstAccessKey + "/20261209/" + tstRegion + "/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + sign
	if gotAuth != want {
		t.Fatalf("authorization =\n got %q\nwant %q", gotAuth, want)
	}
}

// TestS3StorePutObjectError surfaces the store's error code on failure.
func TestS3StorePutObjectError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><Error><Code>AccessDenied</Code><Message>Access denied.</Message></Error>`))
	}))
	defer server.Close()
	store, err := NewS3Store(S3Config{Endpoint: server.URL, AccessKey: tstAccessKey, SecretKey: tstSecretKey, Bucket: "b", Region: tstRegion, Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	err = store.PutObject(context.Background(), "k.json", []byte("x"))
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("error = %v", err)
	}
}

// TestS3StorePutObjectEmptyKey rejects an empty key without touching the
// wire.
func TestS3StorePutObjectEmptyKey(t *testing.T) {
	store, err := NewS3Store(S3Config{Endpoint: "http://ep:9000", AccessKey: "a", SecretKey: "s", Bucket: "b"})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	if err := store.PutObject(context.Background(), "", []byte("x")); err == nil {
		t.Fatal("empty key accepted")
	}
}

// TestS3StoreDeleteObjectRequestShape pins the wire shape of one
// DeleteObject (the memory export GC worker's orphan reclamation): DELETE
// path-style URL, empty payload hash in x-amz-content-sha256, SigV4
// signature recomputed with the fixed clock, HTTP 204 = success.
func TestS3StoreDeleteObjectRequestShape(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotSHA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.EscapedPath()
		gotAuth = r.Header.Get("Authorization")
		gotSHA = r.Header.Get("X-Amz-Content-Sha256")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	store, err := NewS3Store(S3Config{
		Endpoint:  server.URL,
		AccessKey: tstAccessKey,
		SecretKey: tstSecretKey,
		Bucket:    "agentteams-storage",
		Region:    tstRegion,
		Now:       func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	if err := store.DeleteObject(context.Background(), "memory-exports/human/h1/old.json"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if gotMethod != http.MethodDelete {
		t.Fatalf("method = %q, want DELETE", gotMethod)
	}
	if gotPath != "/agentteams-storage/memory-exports/human/h1/old.json" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotSHA != emptyHash {
		t.Fatalf("x-amz-content-sha256 = %q, want empty payload hash", gotSHA)
	}
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	sign := sigFor(t, tstSecretKey, tstRegion, fixedNow, http.MethodDelete, "/agentteams-storage/memory-exports/human/h1/old.json", "", u.Host, emptyHash)
	want := "AWS4-HMAC-SHA256 Credential=" + tstAccessKey + "/20261209/" + tstRegion + "/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + sign
	if gotAuth != want {
		t.Fatalf("authorization =\n got %q\nwant %q", gotAuth, want)
	}
}

// TestS3StoreDeleteObjectError surfaces the store's error code on a failed
// delete (e.g. credentials without delete permission).
func TestS3StoreDeleteObjectError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><Error><Code>AccessDenied</Code><Message>Access denied.</Message></Error>`))
	}))
	defer server.Close()
	store, err := NewS3Store(S3Config{Endpoint: server.URL, AccessKey: tstAccessKey, SecretKey: tstSecretKey, Bucket: "b", Region: tstRegion, Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	err = store.DeleteObject(context.Background(), "k.json")
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("error = %v", err)
	}
}

// TestS3StoreDeleteObjectMissingKeyIsSuccess documents S3 semantics:
// deleting a key the store does not hold still answers 204 (idempotent
// delete), so a GC pass that re-issues a raced delete succeeds.
func TestS3StoreDeleteObjectMissingKeyIsSuccess(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.WriteHeader(http.StatusNoContent) // S3: missing key deletes fine
	}))
	defer server.Close()
	store, err := NewS3Store(S3Config{Endpoint: server.URL, AccessKey: tstAccessKey, SecretKey: tstSecretKey, Bucket: "b", Region: tstRegion, Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	if err := store.DeleteObject(context.Background(), "never-uploaded.json"); err != nil {
		t.Fatalf("DeleteObject of missing key: %v", err)
	}
	if gotPath != "/b/never-uploaded.json" {
		t.Fatalf("path = %q", gotPath)
	}
}

// TestS3StoreDeleteObjectEmptyKey rejects an empty key without touching
// the wire.
func TestS3StoreDeleteObjectEmptyKey(t *testing.T) {
	store, err := NewS3Store(S3Config{Endpoint: "http://ep:9000", AccessKey: "a", SecretKey: "s", Bucket: "b"})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	if err := store.DeleteObject(context.Background(), ""); err == nil {
		t.Fatal("empty key accepted")
	}
}
