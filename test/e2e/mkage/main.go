// mkage 为异地备份 E2E 提供 age X25519 密钥对生成、S3 建桶（SigV4 PUT）、远端桶对象枚举及内置 SigV4 S3 服务。
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/captain/ferry/internal/s3c"
)

func hmacSHA(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func makeBucket(endpoint, bucket, ak, sk string) error {
	u, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil {
		return err
	}
	const emptySHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	epath := "/" + bucket
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	region := "us-east-1"

	req, err := http.NewRequest(http.MethodPut, u.Scheme+"://"+u.Host+epath, nil)
	if err != nil {
		return err
	}
	req.Host = u.Host
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", emptySHA)
	signed := "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{
		http.MethodPut, epath, "",
		"host:" + u.Host + "\nx-amz-content-sha256:" + emptySHA + "\nx-amz-date:" + amzDate + "\n",
		signed, emptySHA,
	}, "\n")
	scope := day + "/" + region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
	k := hmacSHA([]byte("AWS4"+sk), day)
	k = hmacSHA(k, region)
	k = hmacSHA(k, "s3")
	k = hmacSHA(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+ak+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: mkage genkey | mkbucket <endpoint> <bucket> <ak> <sk> | list <endpoint> <bucket> <prefix> <ak> <sk> | serve-s3 <addr> <ak> <sk>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "genkey":
		id, err := age.GenerateX25519Identity()
		if err != nil {
			panic(err)
		}
		fmt.Printf("%s\t%s\n", id.Recipient().String(), id.String())
	case "mkbucket":
		if len(os.Args) < 6 {
			os.Exit(2)
		}
		if err := makeBucket(os.Args[2], os.Args[3], os.Args[4], os.Args[5]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("ok")
	case "list":
		if len(os.Args) < 7 {
			os.Exit(2)
		}
		cl, err := s3c.New(os.Args[2], os.Args[3], "us-east-1", os.Args[5], os.Args[6], true)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		objs, err := cl.List(context.Background(), os.Args[4])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, o := range objs {
			fmt.Printf("%s\t%d\n", o.Key, o.Size)
		}
	case "serve-s3":
		if len(os.Args) < 5 {
			os.Exit(2)
		}
		if err := http.ListenAndServe(os.Args[2], newSigV4S3(os.Args[3], os.Args[4])); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		os.Exit(2)
	}
}
