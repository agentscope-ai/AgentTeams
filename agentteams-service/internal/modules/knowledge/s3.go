package knowledge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// s3.go is the minimal S3-compatible object-store client the service speaks
// to its object store with: ListObjectsV2 (continuation-token paginated),
// GetObject, PutObject (the memory export worker's blob write) and
// DeleteObject (the memory export GC worker's orphan reclamation), all
// signed with AWS Signature Version 4. It is deliberately stdlib-only (no
// SDK dependency in the service go.mod) and speaks only the request shapes
// the indexer/export/GC paths need, against path-style endpoints
// (endpoint/<bucket>/<key>) as used by the embedded MinIO/RustFS storage.

// S3Config is the endpoint and credential configuration.
type S3Config struct {
	Endpoint  string // e.g. http://minio:9000
	AccessKey string
	SecretKey string
	Bucket    string
	// Region is the SigV4 credential-scope region. Stores that do not
	// validate region accept any non-empty value; default "us-east-1".
	Region string
	// Client is optional; default is a 30s-timeout client.
	Client *http.Client
	// Now is injectable for deterministic signing in tests.
	Now func() time.Time
}

// S3Store is the minimal S3 client (see s3.go header).
type S3Store struct {
	cfg    S3Config
	client *http.Client
	scheme string
	host   string // host:port of the endpoint
}

// NewS3Store validates the configuration and builds the client.
func NewS3Store(cfg S3Config) (*S3Store, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, fmt.Errorf("knowledge/s3: endpoint and bucket are required")
	}
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || endpoint.Scheme == "" || endpoint.Host == "" {
		return nil, fmt.Errorf("knowledge/s3: invalid endpoint %q", cfg.Endpoint)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &S3Store{cfg: cfg, client: cfg.Client, scheme: endpoint.Scheme, host: endpoint.Host}, nil
}

// Bucket is the configured bucket name.
func (s *S3Store) Bucket() string { return s.cfg.Bucket }

// S3Object is one object key with its S3 metadata.
type S3Object struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string
}

const (
	maxListPages   = 1000 // guard against runaway continuation loops
	maxObjectBytes = 16 * 1024 * 1024
)

type listObjectsV2Response struct {
	XMLName               xml.Name      `xml:"ListBucketResult"`
	IsTruncated           bool          `xml:"IsTruncated"`
	NextContinuationToken string        `xml:"NextContinuationToken"`
	Contents              []s3ObjectXML `xml:"Contents"`
}

type s3ObjectXML struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	Size         int64  `xml:"Size"`
	ETag         string `xml:"ETag"`
}

type s3ErrorXML struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

// ListObjects returns every object under prefix, following the
// continuation-token pages of ListObjectsV2 (1000 keys per page).
func (s *S3Store) ListObjects(ctx context.Context, prefix string) ([]S3Object, error) {
	var out []S3Object
	token := ""
	for page := 0; page < maxListPages; page++ {
		q := url.Values{}
		q.Set("list-type", "2")
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		q.Set("max-keys", "1000")
		if token != "" {
			q.Set("continuation-token", token)
		}
		status, body, err := s.do(ctx, http.MethodGet, "/"+s.cfg.Bucket+"/", q, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, s.errorFrom(status, body, "ListObjectsV2")
		}
		var parsed listObjectsV2Response
		if err := xml.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("knowledge/s3: parse ListObjectsV2: %w", err)
		}
		for _, c := range parsed.Contents {
			obj := S3Object{Key: c.Key, Size: c.Size, ETag: c.ETag}
			if t, err := time.Parse(time.RFC3339, c.LastModified); err == nil {
				obj.LastModified = t.UTC()
			}
			out = append(out, obj)
		}
		if !parsed.IsTruncated || parsed.NextContinuationToken == "" {
			return out, nil
		}
		token = parsed.NextContinuationToken
	}
	return nil, fmt.Errorf("knowledge/s3: more than %d ListObjectsV2 pages under prefix %q", maxListPages, prefix)
}

// GetObject returns one object body (capped at maxObjectBytes).
func (s *S3Store) GetObject(ctx context.Context, key string) ([]byte, error) {
	if key == "" {
		return nil, fmt.Errorf("knowledge/s3: empty object key")
	}
	path := "/" + s.cfg.Bucket + "/" + escapedKeyPath(key)
	status, body, err := s.do(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, s.errorFrom(status, body, "GetObject "+key)
	}
	return body, nil
}

// PutObject uploads one object body under key (the memory export worker
// writes its blobs through this; the blob content is caller-owned bytes).
// It succeeds on HTTP 200; anything else is an error with the store's
// error code. The x-amz-content-sha256 header carries the payload hash,
// exactly as for GET (the shared do() signer).
func (s *S3Store) PutObject(ctx context.Context, key string, content []byte) error {
	if key == "" {
		return fmt.Errorf("knowledge/s3: empty object key")
	}
	path := "/" + s.cfg.Bucket + "/" + escapedKeyPath(key)
	status, body, err := s.do(ctx, http.MethodPut, path, nil, content)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return s.errorFrom(status, body, "PutObject "+key)
	}
	return nil
}

// DeleteObject removes one object by key (the memory export GC worker
// reclaims orphaned blobs through this; design 1412-02 L158). S3 semantics:
// the store answers HTTP 204 on success and treats deleting a missing key
// as a success too (idempotent delete), so a GC pass that re-issues a
// raced-or-failed delete needs no existence check first.
func (s *S3Store) DeleteObject(ctx context.Context, key string) error {
	if key == "" {
		return fmt.Errorf("knowledge/s3: empty object key")
	}
	path := "/" + s.cfg.Bucket + "/" + escapedKeyPath(key)
	status, body, err := s.do(ctx, http.MethodDelete, path, nil, nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return s.errorFrom(status, body, "DeleteObject "+key)
	}
	return nil
}

// do executes one SigV4-signed request against the path-style endpoint.
func (s *S3Store) do(ctx context.Context, method, path string, query url.Values, payload []byte) (int, []byte, error) {
	if payload == nil {
		payload = []byte{}
	}
	payloadHash := sha256.Sum256(payload)
	payloadHex := hex.EncodeToString(payloadHash[:])
	now := s.cfg.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	// AWS SigV4 canonical-query rule: URI-encode every name and value
	// except the unreserved set (A-Z a-z 0-9 - _ . ~); in particular "/"
	// in a query value is encoded to %2F (unlike in the canonical URI). We
	// send this exact canonical string on the wire too (minio-go behaviour),
	// so the server's re-canonicalization of the received query matches the
	// string we signed whether it uses the raw query or decodes-then-reencodes.
	canonicalQuery := ""
	if len(query) > 0 {
		type qp struct{ k, v string }
		var pairs []qp
		for k := range query {
			for _, v := range query[k] {
				pairs = append(pairs, qp{k, v})
			}
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].k != pairs[j].k {
				return pairs[i].k < pairs[j].k
			}
			return pairs[i].v < pairs[j].v
		})
		parts := make([]string, 0, len(pairs))
		for _, p := range pairs {
			parts = append(parts, awsURIEncode(p.k, true)+"="+awsURIEncode(p.v, true))
		}
		canonicalQuery = strings.Join(parts, "&")
	}
	canonicalHeaders := "host:" + s.host + "\n" +
		"x-amz-content-sha256:" + payloadHex + "\n" +
		"x-amz-date:" + amzDate + "\n"
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := method + "\n" + path + "\n" + canonicalQuery + "\n" +
		canonicalHeaders + "\n" + signedHeaders + "\n" + payloadHex

	scope := dateStamp + "/" + s.cfg.Region + "/s3/aws4_request"
	crHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(crHash[:])
	signature := s.signingSignature(dateStamp, scope, stringToSign)

	rawURL := s.scheme + "://" + s.host + path
	if canonicalQuery != "" {
		rawURL += "?" + canonicalQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("knowledge/s3: build request: %w", err)
	}
	req.Header.Set("Host", s.host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHex)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.cfg.AccessKey+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)

	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("knowledge/s3: %s: %w", method, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxObjectBytes+1))
	if err != nil {
		return 0, nil, fmt.Errorf("knowledge/s3: read response: %w", err)
	}
	if len(body) > maxObjectBytes {
		return 0, nil, fmt.Errorf("knowledge/s3: response exceeds the %d byte cap", maxObjectBytes)
	}
	return resp.StatusCode, body, nil
}

func (s *S3Store) signingSignature(dateStamp, scope, stringToSign string) string {
	kDate := hmacSHA256([]byte("AWS4"+s.cfg.SecretKey), dateStamp)
	kRegion := hmacSHA256(kDate, s.cfg.Region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	return hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// awsURIEncode applies RFC 3986 unreserved-preserving percent-encoding with
// the AWS canonical-encoding rules (space is %20, never "+");
// encodeSlash controls whether "/" is encoded.
func awsURIEncode(v string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		if c == '/' && !encodeSlash {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// escapedKeyPath escapes one object key for a path-style request URL: every
// segment is encoded, the separating "/" stays literal.
func escapedKeyPath(key string) string {
	segments := strings.Split(key, "/")
	for i, seg := range segments {
		segments[i] = awsURIEncode(seg, true)
	}
	return strings.Join(segments, "/")
}

func (s *S3Store) errorFrom(status int, body []byte, action string) error {
	var e s3ErrorXML
	if xml.Unmarshal(body, &e) == nil && e.Code != "" {
		return fmt.Errorf("knowledge/s3: %s: HTTP %d %s: %s", action, status, e.Code, e.Message)
	}
	return fmt.Errorf("knowledge/s3: %s: HTTP %d", action, status)
}
