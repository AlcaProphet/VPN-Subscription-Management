package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	stdmail "net/mail"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/log"
	"vpn-sub/internal/mail"
	"vpn-sub/internal/restore"
	"vpn-sub/internal/store"
)

// startSmokeSMTPServer 启动仅监听回环地址的本地 SMTP mock，捕获 DATA 报文字节。
func startSmokeSMTPServer(t *testing.T) (host, port string, messages <-chan []byte) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动 SMTP mock 失败: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	msgCh := make(chan []byte, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				_, _ = conn.Write([]byte("220 smoke SMTP\r\n"))
				inData := false
				var data bytes.Buffer
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if inData {
						if line == ".\r\n" {
							inData = false
							msgCh <- data.Bytes()
							_, _ = conn.Write([]byte("250 queued\r\n"))
							continue
						}
						data.WriteString(line)
						continue
					}
					switch {
					case strings.HasPrefix(line, "EHLO "):
						_, _ = conn.Write([]byte("250 smoke\r\n"))
					case strings.HasPrefix(line, "MAIL FROM:"), strings.HasPrefix(line, "RCPT TO:"):
						_, _ = conn.Write([]byte("250 ok\r\n"))
					case line == "DATA\r\n":
						inData = true
						_, _ = conn.Write([]byte("354 send\r\n"))
					case line == "QUIT\r\n":
						_, _ = conn.Write([]byte("221 bye\r\n"))
						return
					default:
						_, _ = conn.Write([]byte("250 ok\r\n"))
					}
				}
			}(conn)
		}
	}()
	host, port, err = net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return host, port, msgCh
}

func readSmokeTextPart(t *testing.T, msg []byte) (subject, textBody string) {
	t.Helper()
	parsed, err := stdmail.ReadMessage(bytes.NewReader(msg))
	if err != nil {
		t.Fatalf("解析 SMTP 报文失败: %v", err)
	}
	dec := new(mime.WordDecoder)
	subject, err = dec.DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil {
		t.Fatalf("解码主题失败: %v", err)
	}
	media, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || media != "multipart/alternative" || params["boundary"] == "" {
		t.Fatalf("业务邮件应为 multipart/alternative: %q err=%v", parsed.Header.Get("Content-Type"), err)
	}
	mr := multipart.NewReader(parsed.Body, params["boundary"])
	part, err := mr.NextPart()
	if err != nil {
		t.Fatalf("读取 text/plain 部分失败: %v", err)
	}
	raw, err := io.ReadAll(part)
	if err != nil {
		t.Fatal(err)
	}
	return subject, string(raw)
}

// TestMailTemplateIsolatedSmoke 使用隔离临时库 + 本地 SMTP mock 覆盖 API、实际 MIME、审批一封、
// 模板预览零写入及整站备份预检后的模板读取。
func TestMailTemplateIsolatedSmoke(t *testing.T) {
	srv := newFullMigrationServerInMode(t, "prod")
	ctx := context.Background()
	host, port, messages := startSmokeSMTPServer(t)
	for k, v := range map[string]string{
		mail.KeyHost: host, mail.KeyPort: port, mail.KeyFrom: "smoke@example.com",
		mail.KeySecurity: config.SMTPSecurityPlain, config.SMTPAuthRequiredKey: "false",
		mail.KeyScopes: `["approval_notify"]`,
		"site_name":    "Smoke 站点",
		"frontend_url": "https://app.example.com",
	} {
		if err := srv.cfg.Set(ctx, k, v); err != nil {
			t.Fatalf("配置 %s 失败: %v", k, err)
		}
	}
	adminToken := regUser(t, srv, "smoke-admin", "smoke-admin@example.com", "password123")

	customTemplates := make(map[mail.TemplateKind]mail.Template, len(mail.Definitions()))
	for _, def := range mail.Definitions() {
		tpl := mail.Template{Subject: "smoke-" + string(def.ID), Body: def.Default.Body}
		customTemplates[def.ID] = tpl
		w := profileReq(t, srv, http.MethodPut, "/api/admin/settings/mail-templates/"+string(def.ID), adminToken,
			map[string]string{"subject": tpl.Subject, "body": tpl.Body})
		if w.Code != http.StatusOK {
			t.Fatalf("保存模板 %s 应 200: %d %s", def.ID, w.Code, w.Body.String())
		}
	}
	custom := customTemplates[mail.TemplateApprovalApproved]

	beforeCount := serverConfigCount(t, srv)
	w := profileReq(t, srv, http.MethodPost, "/api/admin/settings/mail-templates/password_reset/preview", adminToken,
		map[string]string{"subject": "重置预览", "body": "请打开 {{reset_url}}"})
	if w.Code != http.StatusOK {
		t.Fatalf("预览应 200: %d %s", w.Code, w.Body.String())
	}
	var previewResp struct {
		Data struct {
			TextBody string `json:"text_body"`
			HTMLBody string `json:"html_body"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &previewResp); err != nil {
		t.Fatalf("解析预览响应失败: %v", err)
	}
	if !strings.Contains(previewResp.Data.TextBody, "example.invalid/reset/example-token?source=preview") ||
		!strings.Contains(previewResp.Data.HTMLBody, "example.invalid/reset/example-token?source=preview") {
		t.Fatalf("预览应使用固定合成值: %+v", previewResp.Data)
	}
	if afterCount := serverConfigCount(t, srv); afterCount != beforeCount {
		t.Fatalf("预览不得写库: before=%d after=%d", beforeCount, afterCount)
	}

	res, err := srv.store.DB().ExecContext(ctx,
		`INSERT INTO users (username, email, role, user_source, status) VALUES ('smoke-user','smoke-user@example.com','user','selfreg','pending')`)
	if err != nil {
		t.Fatalf("写入待审批用户失败: %v", err)
	}
	userID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	w = profileReq(t, srv, http.MethodPost, fmt.Sprintf("/api/admin/approvals/%d/approve", userID), adminToken, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("审批通过应 200: %d %s", w.Code, w.Body.String())
	}
	var rawMsg []byte
	select {
	case rawMsg = <-messages:
	case <-time.After(2 * time.Second):
		t.Fatal("未在超时内收到审批通过邮件")
	}
	subject, textBody := readSmokeTextPart(t, rawMsg)
	if subject != custom.Subject || !strings.Contains(textBody, "https://app.example.com") {
		t.Fatalf("实际 MIME 内容异常: subject=%q body=%q", subject, textBody)
	}
	select {
	case extra := <-messages:
		t.Fatalf("审批通过不得叠发第二封邮件: %q", extra)
	case <-time.After(200 * time.Millisecond):
	}

	for key, value := range map[string]string{config.KeyAppMode: "prod", config.KeyConfigured: "true"} {
		if err := srv.cfg.Set(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}
	target := backup.NewService(nil, t.TempDir(), "prod", log.New("error", "console"))
	var candidate *backup.Candidate
	err = srv.backups.WithArchive(ctx, backup.Online, "", "test", backup.PlainGzip, "",
		func(ctx context.Context, _ backup.Manifest, name string) error {
			f, err := os.Open(name)
			if err != nil {
				return err
			}
			candidate, err = target.ExtractArchive(ctx, f, "")
			return errors.Join(err, f.Close())
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := candidate.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := restore.Validate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	targetSt, err := store.Open(candidate.Root().Name(), "app.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := targetSt.Close(); err != nil {
			t.Error(err)
		}
	})
	targetCfg := config.NewService(targetSt, log.New("error", "console"))
	targetMail := mail.NewService(targetCfg, log.New("error", "console"))
	for _, def := range mail.Definitions() {
		want := customTemplates[def.ID]
		tpl, state, err := targetMail.LoadTemplate(ctx, def.ID)
		if err != nil || state != mail.TemplateStateCustomized || tpl != want {
			t.Fatalf("整站备份预检后 %s 模板覆盖未保留: got=%+v want=%+v state=%s err=%v", def.ID, tpl, want, state, err)
		}
	}
}
