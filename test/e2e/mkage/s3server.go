package main

import (
	"crypto/hmac"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type s3Object struct {
	data    []byte
	modTime time.Time
	etag    string
}

type s3Multipart struct {
	bucket string
	key    string
	parts  map[int][]byte
}

// sigV4S3 实现供端到端测试使用的轻量 S3 兼容对象存储：
// 严格校验 AWS Signature V4（AccessKey、SecretKey、CanonicalRequest 与 Payload SHA-256），
// 支持建桶、单文件 PUT、分片上传、ListObjectsV2、GET、HEAD、DELETE 与 /minio/health/live 探活。
type sigV4S3 struct {
	accessKey string
	secretKey string

	mu       sync.Mutex
	buckets  map[string]map[string]s3Object
	uploads  map[string]*s3Multipart
	uploadNo int
}

func newSigV4S3(accessKey, secretKey string) *sigV4S3 {
	return &sigV4S3{
		accessKey: accessKey,
		secretKey: secretKey,
		buckets:   map[string]map[string]s3Object{},
		uploads:   map[string]*s3Multipart{},
	}
}

func (s *sigV4S3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/minio/health/live" {
		w.WriteHeader(http.StatusOK)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeS3Error(w, http.StatusBadRequest, "IncompleteBody", err.Error())
		return
	}
	if status, code, msg := s.verifySigV4(r, body); status != 0 {
		writeS3Error(w, status, code, msg)
		return
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	if trimmed == "" {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket name required")
		return
	}
	bucket, key, _ := strings.Cut(trimmed, "/")
	q := r.URL.Query()

	s.mu.Lock()
	defer s.mu.Unlock()

	if key == "" && r.Method == http.MethodPut {
		if _, exists := s.buckets[bucket]; exists {
			writeS3Error(w, http.StatusConflict, "BucketAlreadyOwnedByYou", "bucket already exists")
			return
		}
		s.buckets[bucket] = map[string]s3Object{}
		w.WriteHeader(http.StatusOK)
		return
	}

	objs, ok := s.buckets[bucket]
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket does not exist")
		return
	}

	switch {
	case key == "" && r.Method == http.MethodGet:
		s.handleList(w, objs, q)
	case r.Method == http.MethodPost && q.Has("uploads"):
		s.uploadNo++
		uid := fmt.Sprintf("u%d", s.uploadNo)
		s.uploads[uid] = &s3Multipart{bucket: bucket, key: key, parts: map[int][]byte{}}
		writeXML(w, http.StatusOK, struct {
			XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
			Bucket   string   `xml:"Bucket"`
			Key      string   `xml:"Key"`
			UploadID string   `xml:"UploadId"`
		}{Bucket: bucket, Key: key, UploadID: uid})
	case r.Method == http.MethodPut && q.Get("uploadId") != "":
		uid := q.Get("uploadId")
		up, exists := s.uploads[uid]
		if !exists || up.bucket != bucket || up.key != key {
			writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
			return
		}
		pn, err := strconv.Atoi(q.Get("partNumber"))
		if err != nil || pn <= 0 {
			writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid partNumber")
			return
		}
		cp := append([]byte(nil), body...)
		up.parts[pn] = cp
		w.Header().Set("ETag", `"`+sha256Hex(cp)[:32]+`"`)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && q.Get("uploadId") != "":
		uid := q.Get("uploadId")
		up, exists := s.uploads[uid]
		if !exists || up.bucket != bucket || up.key != key {
			writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
			return
		}
		var req struct {
			Parts []struct {
				PartNumber int    `xml:"PartNumber"`
				ETag       string `xml:"ETag"`
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &req); err != nil {
			writeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
			return
		}
		var merged []byte
		for _, p := range req.Parts {
			chunk, ok := up.parts[p.PartNumber]
			if !ok {
				writeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("missing part %d", p.PartNumber))
				return
			}
			merged = append(merged, chunk...)
		}
		etag := `"` + sha256Hex(merged)[:32] + `"`
		objs[key] = s3Object{data: merged, modTime: time.Now().UTC(), etag: etag}
		delete(s.uploads, uid)
		writeXML(w, http.StatusOK, struct {
			XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
			Bucket  string   `xml:"Bucket"`
			Key     string   `xml:"Key"`
			ETag    string   `xml:"ETag"`
		}{Bucket: bucket, Key: key, ETag: etag})
	case r.Method == http.MethodDelete && q.Get("uploadId") != "":
		delete(s.uploads, q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		cp := append([]byte(nil), body...)
		etag := `"` + sha256Hex(cp)[:32] + `"`
		objs[key] = s3Object{data: cp, modTime: time.Now().UTC(), etag: etag}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		obj, exists := objs[key]
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
		w.Header().Set("ETag", obj.etag)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet:
		obj, exists := objs[key]
		if !exists {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey", "key does not exist")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
		w.Header().Set("ETag", obj.etag)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)
	case r.Method == http.MethodDelete:
		delete(objs, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

func (s *sigV4S3) handleList(w http.ResponseWriter, objs map[string]s3Object, q url.Values) {
	prefix := q.Get("prefix")
	var keys []string
	for k := range objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	type xmlContent struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
	}
	resp := struct {
		XMLName     xml.Name     `xml:"ListBucketResult"`
		Contents    []xmlContent `xml:"Contents"`
		IsTruncated bool         `xml:"IsTruncated"`
	}{IsTruncated: false}
	for _, k := range keys {
		o := objs[k]
		resp.Contents = append(resp.Contents, xmlContent{
			Key:          k,
			Size:         int64(len(o.data)),
			LastModified: o.modTime.UTC().Format(time.RFC3339),
			ETag:         o.etag,
		})
	}
	writeXML(w, http.StatusOK, resp)
}

func (s *sigV4S3) verifySigV4(r *http.Request, body []byte) (int, string, string) {
	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, "AWS4-HMAC-SHA256 ")
	if !ok {
		return http.StatusForbidden, "AccessDenied", "missing AWS4-HMAC-SHA256 Authorization header"
	}
	var cred, signedHeaders, sigHex string
	for _, part := range strings.Split(rest, ",") {
		k, v, has := strings.Cut(strings.TrimSpace(part), "=")
		if !has {
			continue
		}
		switch k {
		case "Credential":
			cred = v
		case "SignedHeaders":
			signedHeaders = v
		case "Signature":
			sigHex = v
		}
	}
	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 || credParts[3] != "s3" || credParts[4] != "aws4_request" || signedHeaders == "" || sigHex == "" {
		return http.StatusForbidden, "AccessDenied", "malformed Authorization header"
	}
	ak, day, region := credParts[0], credParts[1], credParts[2]
	if ak != s.accessKey {
		return http.StatusForbidden, "InvalidAccessKeyId", "access key does not match"
	}

	amzDate := r.Header.Get("x-amz-date")
	payloadHash := r.Header.Get("x-amz-content-sha256")
	if amzDate == "" || payloadHash == "" {
		return http.StatusForbidden, "AccessDenied", "missing x-amz-date or x-amz-content-sha256"
	}
	if payloadHash != "UNSIGNED-PAYLOAD" && payloadHash != "STREAMING-AWS4-HMAC-SHA256-PAYLOAD" {
		if actual := sha256Hex(body); !strings.EqualFold(actual, payloadHash) {
			return http.StatusBadRequest, "XAmzContentSHA256Mismatch", "payload SHA-256 mismatch"
		}
	}

	canonURI := r.URL.RawPath
	if canonURI == "" {
		canonURI = escapeS3Path(r.URL.Path)
	}
	canonQuery := canonicalS3Query(r.URL.Query())

	var hdrBuf strings.Builder
	for _, h := range strings.Split(signedHeaders, ";") {
		hl := strings.ToLower(strings.TrimSpace(h))
		var val string
		if hl == "host" {
			val = strings.TrimSpace(r.Host)
		} else {
			vals := r.Header.Values(hl)
			trimmed := make([]string, len(vals))
			for i, v := range vals {
				trimmed[i] = strings.TrimSpace(v)
			}
			val = strings.Join(trimmed, ",")
		}
		hdrBuf.WriteString(hl)
		hdrBuf.WriteByte(':')
		hdrBuf.WriteString(val)
		hdrBuf.WriteByte('\n')
	}

	canonical := strings.Join([]string{
		r.Method,
		canonURI,
		canonQuery,
		hdrBuf.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := day + "/" + region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
	k := hmacSHA([]byte("AWS4"+s.secretKey), day)
	k = hmacSHA(k, region)
	k = hmacSHA(k, "s3")
	k = hmacSHA(k, "aws4_request")
	expected := hmacSHA(k, toSign)
	got, err := hex.DecodeString(sigHex)
	if err != nil || !hmac.Equal(got, expected) {
		return http.StatusForbidden, "SignatureDoesNotMatch", "request signature mismatch"
	}
	return 0, "", ""
}

func unreservedS3(ch byte) bool {
	return ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_' || ch == '.' || ch == '~'
}

func escapeS3Path(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		ch := p[i]
		if ch == '/' || unreservedS3(ch) {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func escapeS3Query(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if unreservedS3(s[i]) {
			b.WriteByte(s[i])
		} else {
			fmt.Fprintf(&b, "%%%02X", s[i])
		}
	}
	return b.String()
}

func canonicalS3Query(q url.Values) string {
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
			parts = append(parts, escapeS3Query(k)+"="+escapeS3Query(v))
		}
	}
	return strings.Join(parts, "&")
}

func writeXML(w http.ResponseWriter, status int, v any) {
	b, _ := xml.Marshal(v)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeS3Error(w http.ResponseWriter, status int, code, msg string) {
	writeXML(w, status, struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}{Code: code, Message: msg})
}
