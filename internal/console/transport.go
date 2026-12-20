package console

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type channel struct {
	Type, URL, Server, From, To, User, SecretFile string
	secret                                        string
	fingerprint                                   string
}

type notification struct {
	Group                string `json:",omitempty"`
	Start, End           int64  `json:",omitempty"`
	ID, Event, Job, Kind string
	At                   int64
}

var badRoute = errors.New("通知配置无效，请检查渠道名称、HTTPS 地址、邮件参数和独立密钥文件")

func loadChannels(path string) (map[string]channel, error) {
	routes := map[string]channel{}
	if path == "" {
		return routes, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 65536 {
		return nil, badRoute
	}
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if dec.Decode(&routes) != nil || dec.Decode(new(any)) != io.EOF || len(routes) == 0 || len(routes) > 16 {
		return nil, badRoute
	}
	for id, r := range routes {
		if !key.MatchString(id) {
			return nil, badRoute
		}
		switch r.Type {
		case "webhook":
			u, err := url.Parse(r.URL)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || r.Server != "" || r.From != "" || r.To != "" || r.User != "" {
				return nil, badRoute
			}
		case "email":
			host, port, err := net.SplitHostPort(r.Server)
			p, e := strconv.Atoi(port)
			if err != nil || host == "" || e != nil || p < 1 || p > 65535 || r.User == "" || strings.ContainsAny(r.User, "\r\n\x00") || r.URL != "" {
				return nil, badRoute
			}
			for _, a := range []string{r.From, r.To} {
				m, err := mail.ParseAddress(a)
				if err != nil || m.Address != a || strings.ContainsAny(a, "\r\n") {
					return nil, badRoute
				}
			}
		default:
			return nil, badRoute
		}
		secret, err := readSecret(r.SecretFile)
		if err != nil || r.Type == "webhook" && len(secret) < 32 {
			return nil, badRoute
		}
		r.secret = secret
		// A password rotation keeps the same destination. Endpoint changes do not.
		raw, _ := json.Marshal(r)
		r.fingerprint = fmt.Sprintf("%x", sha256.Sum256(raw))
		routes[id] = r
	}
	return routes, nil
}
func readSecret(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", badRoute
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", badRoute
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 4096 {
		return "", badRoute
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	value := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if err != nil || len(raw) > 4096 || value == "" || strings.ContainsAny(value, "\n\r\x00") {
		return "", badRoute
	}
	return value, nil
}

// A receipt is safe for the UI and never includes the endpoint or server response body.
type receipt struct {
	ok, retry bool
	detail    string
}

var temporary = receipt{false, true, "连接或投递失败"}

func postHook(ctx context.Context, transport http.RoundTripper, r channel, n notification) receipt {
	raw, _ := json.Marshal(n)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(raw))
	if err != nil {
		return receipt{false, false, "地址无效"}
	}
	mac := hmac.New(sha256.New, []byte(r.secret))
	mac.Write(raw)
	req.Header.Set("X-Alink-Signature", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
	req.Header.Set("Idempotency-Key", n.ID)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return temporary
	}
	resp.Body.Close()
	code := resp.StatusCode
	return receipt{code >= 200 && code < 300, code == 408 || code == 429 || code >= 500, fmt.Sprintf("HTTP %d", code)}
}

func sendMail(conn net.Conn, host string, r channel, n notification) error {
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()
	if err = client.Auth(smtp.PlainAuth("", r.User, r.secret, host)); err != nil {
		return err
	}
	if err = client.Mail(r.From); err != nil {
		return err
	}
	if err = client.Rcpt(r.To); err != nil {
		return err
	}
	body, err := client.Data()
	if err != nil {
		return err
	}
	title := map[string]string{"maintenance": "备份系统维护预告", "reminder": "备份告警待认领", "escalated": "备份告警持续未解除", "raised": "备份系统告警", "resolved": "备份系统恢复", "test": "通知渠道测试"}[n.Event]
	raw, _ := json.Marshal(n)
	_, err = fmt.Fprintf(body, "From: %s\r\nTo: %s\r\nDate: %s\r\nMessage-ID: <%s@alinkbackup.local>\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s\r\n", r.From, r.To, time.Unix(n.At, 0).UTC().Format(time.RFC1123Z), n.ID, mime.BEncoding.Encode("UTF-8", title), raw)
	if err != nil {
		return err
	}
	// A positive reply to DATA confirms acceptance even if QUIT later fails.
	if err = body.Close(); err != nil {
		return err
	}
	_ = client.Quit()
	return nil
}

func deliver(ctx context.Context, r channel, n notification) receipt {
	if r.Type == "webhook" {
		return postHook(ctx, nil, r, n)
	}
	host, _, _ := net.SplitHostPort(r.Server)
	dialer := tls.Dialer{Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", r.Server)
	if err != nil {
		return temporary
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if err = sendMail(conn, host, r, n); err != nil {
		var status *textproto.Error
		if errors.As(err, &status) {
			return receipt{false, status.Code/100 == 4, fmt.Sprintf("SMTP %d", status.Code)}
		}
		return temporary
	}
	return receipt{true, false, "SMTP 已接受"}
}
