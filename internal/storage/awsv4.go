package storage

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"time"
)

// awsV4Signer produces AWS Signature Version 4 request signatures.
// R2 accepts the same signing algorithm as AWS S3.
type awsV4Signer struct {
	keyID   string
	secret  string
	region  string
	service string
}

func sha256hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func (s *awsV4Signer) sign(req *http.Request, body []byte) {
	s.signHash(req, sha256hex(body))
}

func (s *awsV4Signer) signHash(req *http.Request, payloadHash string) {
	now := time.Now().UTC()
	date := now.Format("20060102")
	datetime := now.Format("20060102T150405Z")

	req.Header.Set("x-amz-date", datetime)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if req.Header.Get("Host") == "" {
		req.Header.Set("Host", req.URL.Host)
	}

	// Canonical headers — only sign Host, x-amz-*, and Content-Type.
	var signedKeys []string
	headers := map[string]string{}
	for k, vv := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || strings.HasPrefix(lk, "x-amz-") || lk == "content-type" {
			trimmed := make([]string, len(vv))
			for i, v := range vv {
				trimmed[i] = strings.TrimSpace(v)
			}
			headers[lk] = strings.Join(trimmed, ",")
			signedKeys = append(signedKeys, lk)
		}
	}
	sort.Strings(signedKeys)
	var canonHeaders, signedHeadersStr strings.Builder
	for _, k := range signedKeys {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	for i, k := range signedKeys {
		if i > 0 {
			signedHeadersStr.WriteByte(';')
		}
		signedHeadersStr.WriteString(k)
	}

	canonReq := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		req.URL.RawQuery,
		canonHeaders.String(),
		signedHeadersStr.String(),
		payloadHash,
	}, "\n")

	credScope := strings.Join([]string{date, s.region, s.service, "aws4_request"}, "/")
	strToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		datetime,
		credScope,
		sha256hex([]byte(canonReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+s.secret), []byte(date))
	kRegion := hmacSHA256(kDate, []byte(s.region))
	kService := hmacSHA256(kRegion, []byte(s.service))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	sig := hex.EncodeToString(hmacSHA256(kSigning, []byte(strToSign)))

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+
		s.keyID+"/"+credScope+
		", SignedHeaders="+signedHeadersStr.String()+
		", Signature="+sig)
}
