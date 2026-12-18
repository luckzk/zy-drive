// SPDX-License-Identifier: MPL-2.0
package logredact

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestRedactSecrets(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{
			"onedrive delta url",
			`changefeed: mount m1: Get "https://graph.microsoft.com/v1.0/me/drive/root/delta?token=abc123XYZ&$top=100": dial tcp: i/o timeout (retry in 30s)`,
			`changefeed: mount m1: Get "https://graph.microsoft.com/v1.0/me/drive/root/delta?token=***&$top=***": dial tcp: i/o timeout (retry in 30s)`,
		},
		{
			"google pageToken url keeps error code",
			`drive: changes list: googleapi: Error 400: Invalid pageToken, https://www.googleapis.com/drive/v3/changes?pageToken=tok-9f8e7d&spaces=drive`,
			`drive: changes list: googleapi: Error 400: Invalid pageToken, https://www.googleapis.com/drive/v3/changes?pageToken=***&spaces=***`,
		},
		{
			"presigned s3 url",
			`Get https://bucket.s3.amazonaws.com/key.bin?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIA123%2F20261218&X-Amz-Signature=deadbeefcafe: 403 Forbidden`,
			`Get https://bucket.s3.amazonaws.com/key.bin?X-Amz-Algorithm=***&X-Amz-Credential=***&X-Amz-Signature=***: 403 Forbidden`,
		},
		{
			"proxy userinfo",
			`oauth refresh: via proxy http://alice:s3cretpw@proxy.example.com:8080 failed: connection refused`,
			`oauth refresh: via proxy http://***@proxy.example.com:8080 failed: connection refused`,
		},
		{
			"fragment token",
			`callback https://app.example.com/auth#access_token=ya29.abc&token_type=Bearer&expires_in=3600`,
			`callback https://app.example.com/auth#access_token=***&token_type=***&expires_in=***`,
		},
		{
			"long opaque path segment",
			`onedrive: PUT https://sn3302.up.1drv.com/up/AbCdEfGh1234567890AbCdEfGh1234567890AbCdEfGh12345678 failed: 401`,
			`onedrive: PUT https://sn3302.up.1drv.com/up/*** failed: 401`,
		},
		{
			// mpv echoes the loopback playback URL (32-hex
			// token in the path) into /tmp/zydrive-mpv.log.
			"loopback preview token path",
			`[ffmpeg] Opening 'http://127.0.0.1:54321/preview/0123456789abcdef0123456789abcdef' for reading`,
			`[ffmpeg] Opening 'http://127.0.0.1:54321/preview/***' for reading`,
		},
		{
			"authorization bearer header",
			`request failed: Authorization: Bearer ya29.AHES6ZRn1234567890 (status 401)`,
			`request failed: Authorization: Bearer *** (status 401)`,
		},
		{
			"authorization basic header",
			`Authorization: Basic dXNlcjpwYXNzd29yZA== rejected`,
			`Authorization: Basic *** rejected`,
		},
		{
			"authorization header map dump",
			`headers map[Authorization:[Bearer abc123token] Content-Type:[application/json]]`,
			`headers map[Authorization:[***] Content-Type:[application/json]]`,
		},
		{
			"cookie header keeps names",
			`Cookie: session=abc123; theme=dark; csrftoken=xyz789`,
			`Cookie: session=***; theme=***; csrftoken=***`,
		},
		{
			"set-cookie keeps attributes",
			`Set-Cookie: sid=abc123; Path=/; Expires=Wed, 21 Oct 2026 07:28:00 GMT; HttpOnly`,
			`Set-Cookie: sid=***; Path=/; Expires=Wed, 21 Oct 2026 07:28:00 GMT; HttpOnly`,
		},
		{
			"json tokens",
			`token endpoint: {"access_token":"ya29.abc","refresh_token":"1//0gXYZ","expires_in":3600,"token_type":"Bearer"}`,
			`token endpoint: {"access_token":"***","refresh_token":"***","expires_in":3600,"token_type":"***"}`,
		},
		{
			"escaped json in quoted error",
			`err="{\"access_token\":\"ya29.abc\",\"error\":\"invalid_grant\"}"`,
			`err="{\"access_token\":\"***\",\"error\":\"invalid_grant\"}"`,
		},
		{
			"dropbox cursor json",
			`dropbox: {"cursor":"AAH1234567890cursorvalue","has_more":true}`,
			`dropbox: {"cursor":"***","has_more":true}`,
		},
		{
			"form body",
			`grant_type=refresh_token&refresh_token=1//0gXYZ&client_id=abc.apps.googleusercontent.com&client_secret=GOCSPX-123456`,
			`grant_type=refresh_token&refresh_token=***&client_id=abc.apps.googleusercontent.com&client_secret=***`,
		},
		{
			"colon password",
			`login failed for user bob, password: hunter2 (attempt 3)`,
			`login failed for user bob, password: *** (attempt 3)`,
		},
		{
			"api key phrase",
			`api key: sk-1234567890abcdef not accepted`,
			`api key: *** not accepted`,
		},
		{
			"bare bearer",
			`retrying with Bearer abc123.def456-ghi789 after 401`,
			`retrying with Bearer *** after 401`,
		},
		{
			"bare jwt",
			`id token eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturepart123 expired`,
			`id token *** expired`,
		},
		{
			"delta link json value",
			`{"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/drive/root/delta?token=abc123","value":[]}`,
			`{"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/drive/root/delta?token=***","value":[]}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Redact(c.in); got != c.want {
				t.Errorf("Redact(%q)\n got %q\nwant %q", c.in, got, c.want)
			}
			if got := Redact(c.want); got != c.want {
				t.Errorf("Redact not idempotent: Redact(%q) = %q", c.want, got)
			}
		})
	}
}

// Ordinary log lines — shapes copied from real log.Printf
// call sites — must pass through byte-identical, or the
// redactor becomes a diagnostics tax on every line.
func TestRedactOrdinaryLinesUnchanged(t *testing.T) {
	lines := []string{
		`2026/12/18 11:48:48 [fp-poll] level=info mount="OneDrive sp" kind=onedrive lane=incremental kick=false queue=0s dur=412ms pages=1 changes=3 result=ok`,
		`2026/12/18 11:53:48 [fp-poll-summary] window=5m0s mounts=2 rounds=20 changes=3 errors=0 maxQueue=0s inFlight=inc:0,base:0 | OneDrive sp:rounds=10 avg=400ms maxq=0s chg=3 err=0`,
		`desktop: log file /Users/zy/.config/zy-drive/logs/desktop.log`,
		`oauth exchange: provider=drive verifier_len=43 redirect_uri=http://127.0.0.1:18080/oauth/callback`,
		`token write-back: mount m-123: decrypt failed: cipher: message authentication failed`,
		`s3: abort incomplete upload key=backups/2026/photo.jpg uploadId=abc123def456: dial tcp: i/o timeout`,
		`browse: mount=m-123 ref=root: googleapi: Error 404: File not found, notFound`,
		`sync: 清理未完成分片：发现 3 个，清理 2 个，跳过 1 个（太新），失败 0 个`,
		`fp-helper: up (pid 1234, version 0.73.0, fpapi port 18081)`,
		`agents: restored 2 agent(s) from db`,
		`{"error":"invalid_grant","code":"invalid_grant","error_description":"Token has been expired or revoked."}`,
		`Bearer authentication failed, falling back to anonymous`,
		`state=running domain=zydrive-m1 last_error=`,
		`preview: provider has no ranged reads, discarding 1048576 bytes`,
		`changefeed: mount m1: context deadline exceeded (retry in 1m0s)`,
		// Short hex / hashed file names / Drive IDs in paths
		// are diagnostics, not tokens: unchanged.
		`preview: GET http://127.0.0.1:54321/preview/abc123 200`,
		`s3: head https://bucket.example.com/backups/0123456789abcdef0123456789abcdef.jpg 200`,
		`drive: stat https://www.googleapis.com/drive/v3/files/1AbC_dEf-GhIjKlMnOpQrStUvWxYz0123456789abcd 200`,
	}
	for _, line := range lines {
		if got := Redact(line); got != line {
			t.Errorf("ordinary line changed:\n in %q\nout %q", line, got)
		}
	}
}

func TestWriterLineBuffering(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out)

	// Credential split across Write calls must not leak its
	// first half: nothing is forwarded before the newline.
	for _, chunk := range []string{
		"2026/12/18 11:48:48 changefeed: Get https://graph.microsoft.com/delta?token=abc",
		"123XYZ",
		" failed\nnext line ok\npartial tail",
	} {
		n, err := w.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	want := "2026/12/18 11:48:48 changefeed: Get https://graph.microsoft.com/delta?token=*** failed\nnext line ok\n"
	if out.String() != want {
		t.Errorf("after writes:\n got %q\nwant %q", out.String(), want)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if out.String() != want+"partial tail" {
		t.Errorf("after Flush: got %q", out.String())
	}
	// Flush with nothing held is a no-op.
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if out.String() != want+"partial tail" {
		t.Errorf("second Flush changed output: %q", out.String())
	}
}

func TestWriterConcurrentLines(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				// One Write per line, as the standard logger
				// does (log.Output is serialized): concurrent
				// lines must land whole, never interleaved.
				_, _ = fmt.Fprintf(w, "g%d line %d token=abc123\n", g, i)
			}
		}(g)
	}
	wg.Wait()
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 400 {
		t.Fatalf("got %d lines, want 400", len(lines))
	}
	for _, line := range lines {
		if strings.Contains(line, "abc123") || !strings.HasSuffix(line, "token=***") {
			t.Errorf("bad line %q", line)
		}
	}
}
