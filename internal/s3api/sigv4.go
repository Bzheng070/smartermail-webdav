package s3api

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

var (
	errMissingAuth    = errors.New("AccessDenied")
	errInvalidKey     = errors.New("InvalidAccessKeyId")
	errSigMismatch    = errors.New("SignatureDoesNotMatch")
	errUnsupportedAlg = errors.New("InvalidArgument")
)

// verifySigV4 validates either an Authorization: AWS4-HMAC-SHA256 header or
// a presigned URL query signature (X-Amz-Algorithm=AWS4-HMAC-SHA256).
func verifySigV4(r *http.Request, accessKey, secretKey string) error {
	if auth := r.Header.Get("Authorization"); auth != "" {
		return verifyHeaderSigV4(r, auth, accessKey, secretKey)
	}
	if r.URL.Query().Get("X-Amz-Algorithm") != "" {
		return verifyQuerySigV4(r, accessKey, secretKey)
	}
	return errMissingAuth
}

func verifyHeaderSigV4(r *http.Request, authHeader, accessKey, secretKey string) error {
	const prefix = "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(authHeader, prefix) {
		return errUnsupportedAlg
	}

	parts := parseSigV4Params(strings.TrimPrefix(authHeader, prefix))
	cred := parts["Credential"]
	signedHeadersStr := parts["SignedHeaders"]
	providedSig := parts["Signature"]
	if cred == "" || signedHeadersStr == "" || providedSig == "" {
		return errSigMismatch
	}

	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 || credParts[4] != "aws4_request" {
		return errSigMismatch
	}
	reqAccessKey := credParts[0]
	dateStamp := credParts[1]
	region := credParts[2]
	service := credParts[3]

	if subtle.ConstantTimeCompare([]byte(reqAccessKey), []byte(accessKey)) != 1 {
		return errInvalidKey
	}

	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		amzDate = r.Header.Get("Date")
	}
	if amzDate == "" {
		return errSigMismatch
	}

	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = "UNSIGNED-PAYLOAD"
	}

	signedHeaders := strings.Split(signedHeadersStr, ";")
	canonicalReq := buildCanonicalRequest(r, signedHeaders, payloadHash, false)
	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	expectedSig := computeSigV4(secretKey, dateStamp, region, service, amzDate, scope, canonicalReq)

	if subtle.ConstantTimeCompare([]byte(strings.ToLower(providedSig)), []byte(expectedSig)) != 1 {
		return errSigMismatch
	}
	return nil
}

func verifyQuerySigV4(r *http.Request, accessKey, secretKey string) error {
	q := r.URL.Query()
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		return errUnsupportedAlg
	}
	cred := q.Get("X-Amz-Credential")
	amzDate := q.Get("X-Amz-Date")
	signedHeadersStr := q.Get("X-Amz-SignedHeaders")
	providedSig := q.Get("X-Amz-Signature")
	if cred == "" || amzDate == "" || signedHeadersStr == "" || providedSig == "" {
		return errSigMismatch
	}

	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 || credParts[4] != "aws4_request" {
		return errSigMismatch
	}
	if subtle.ConstantTimeCompare([]byte(credParts[0]), []byte(accessKey)) != 1 {
		return errInvalidKey
	}

	dateStamp, region, service := credParts[1], credParts[2], credParts[3]
	signedHeaders := strings.Split(signedHeadersStr, ";")
	canonicalReq := buildCanonicalRequest(r, signedHeaders, "UNSIGNED-PAYLOAD", true)
	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	expectedSig := computeSigV4(secretKey, dateStamp, region, service, amzDate, scope, canonicalReq)

	if subtle.ConstantTimeCompare([]byte(strings.ToLower(providedSig)), []byte(expectedSig)) != 1 {
		return errSigMismatch
	}
	return nil
}

func parseSigV4Params(s string) map[string]string {
	out := make(map[string]string)
	for _, kv := range strings.Split(s, ",") {
		kv = strings.TrimSpace(kv)
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		out[strings.TrimSpace(kv[:idx])] = strings.TrimSpace(kv[idx+1:])
	}
	return out
}

func buildCanonicalRequest(r *http.Request, signedHeaders []string, payloadHash string, excludeSigQuery bool) string {
	canonicalURI := canonicalizeURI(r.URL)
	canonicalQuery := canonicalizeQuery(r.URL.RawQuery, excludeSigQuery)

	var headerLines strings.Builder
	normHeaders := make([]string, len(signedHeaders))
	for i, h := range signedHeaders {
		lh := strings.ToLower(strings.TrimSpace(h))
		normHeaders[i] = lh
		var val string
		if lh == "host" {
			val = strings.TrimSpace(r.Host)
		} else {
			vals := r.Header.Values(http.CanonicalHeaderKey(lh))
			cleaned := make([]string, len(vals))
			for j, v := range vals {
				cleaned[j] = collapseSpaces(strings.TrimSpace(v))
			}
			val = strings.Join(cleaned, ",")
		}
		headerLines.WriteString(lh)
		headerLines.WriteByte(':')
		headerLines.WriteString(val)
		headerLines.WriteByte('\n')
	}

	return strings.Join([]string{
		r.Method,
		canonicalURI,
		canonicalQuery,
		headerLines.String(),
		strings.Join(normHeaders, ";"),
		payloadHash,
	}, "\n")
}

func computeSigV4(secretKey, dateStamp, region, service, amzDate, scope, canonicalReq string) string {
	reqHash := sha256Hex([]byte(canonicalReq))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		reqHash,
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	return hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
}

func canonicalizeURI(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		return "/"
	}
	// Decode then re-encode per AWS S3 URI encoding rules (RFC 3986 unreserved + '/').
	decoded, err := url.PathUnescape(p)
	if err != nil {
		return p
	}
	segs := strings.Split(decoded, "/")
	for i, seg := range segs {
		segs[i] = awsURIEncode(seg)
	}
	res := strings.Join(segs, "/")
	if !strings.HasPrefix(res, "/") {
		res = "/" + res
	}
	return res
}

func canonicalizeQuery(rawQuery string, excludeSig bool) string {
	if rawQuery == "" {
		return ""
	}
	type pair struct{ k, v string }
	var pairs []pair
	for _, item := range strings.Split(rawQuery, "&") {
		if item == "" {
			continue
		}
		k, v, hasEq := strings.Cut(item, "=")
		dk, err := url.QueryUnescape(k)
		if err != nil {
			dk = k
		}
		if excludeSig && dk == "X-Amz-Signature" {
			continue
		}
		dv := ""
		if hasEq {
			if unesc, err := url.QueryUnescape(v); err == nil {
				dv = unesc
			} else {
				dv = v
			}
		}
		pairs = append(pairs, pair{k: awsURIEncode(dk), v: awsURIEncode(dv)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

func awsURIEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func collapseSpaces(s string) string {
	var b strings.Builder
	inSpace := false
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
		} else {
			b.WriteByte(s[i])
			inSpace = false
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// isAWSChunked reports whether the request body uses AWS SigV4 streaming chunk framing.
func isAWSChunked(r *http.Request) bool {
	sha := r.Header.Get("X-Amz-Content-Sha256")
	if strings.HasPrefix(sha, "STREAMING-") {
		return true
	}
	ce := strings.ToLower(r.Header.Get("Content-Encoding"))
	return strings.Contains(ce, "aws-chunked")
}

// unwrapBody returns the decoded payload reader and true content length (or -1 if unknown),
// transparently stripping AWS chunked framing when clients like aws-cli or rclone use
// STREAMING-AWS4-HMAC-SHA256-PAYLOAD.
func unwrapBody(r *http.Request) (io.Reader, int64) {
	if !isAWSChunked(r) {
		return r.Body, r.ContentLength
	}
	decodedLen := int64(-1)
	if raw := strings.TrimSpace(r.Header.Get("X-Amz-Decoded-Content-Length")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			decodedLen = n
		}
	}
	return newAWSChunkedReader(r.Body), decodedLen
}

type awsChunkedReader struct {
	br        *bufio.Reader
	remaining int64
	done      bool
}

func newAWSChunkedReader(r io.Reader) *awsChunkedReader {
	return &awsChunkedReader{br: bufio.NewReaderSize(r, 64*1024)}
}

func (a *awsChunkedReader) Read(p []byte) (int, error) {
	if a.done {
		return 0, io.EOF
	}
	for a.remaining == 0 {
		line, err := a.br.ReadString('\n')
		if err != nil {
			if err == io.EOF && line == "" {
				a.done = true
				return 0, io.EOF
			}
			return 0, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		hexPart, _, _ := strings.Cut(line, ";")
		sz, err := strconv.ParseInt(strings.TrimSpace(hexPart), 16, 64)
		if err != nil || sz < 0 {
			return 0, fmt.Errorf("invalid aws-chunked header %q", line)
		}
		if sz == 0 {
			// Consume trailing headers / final CRLF until EOF or empty line.
			for {
				tline, terr := a.br.ReadString('\n')
				if terr != nil || strings.TrimRight(tline, "\r\n") == "" {
					break
				}
			}
			a.done = true
			return 0, io.EOF
		}
		a.remaining = sz
	}

	if int64(len(p)) > a.remaining {
		p = p[:a.remaining]
	}
	n, err := a.br.Read(p)
	a.remaining -= int64(n)
	if a.remaining == 0 && err == nil {
		// Consume trailing \r\n after chunk data
		if cr, e := a.br.ReadByte(); e == nil {
			if cr == '\r' {
				_, _ = a.br.ReadByte() // '\n'
			} else if cr != '\n' {
				_ = a.br.UnreadByte()
			}
		}
	}
	return n, err
}
