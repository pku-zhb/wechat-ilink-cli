package service

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pku-zhb/wechat-ilink-cli/internal/config"
	"github.com/pku-zhb/wechat-ilink-cli/internal/crypto"
	"github.com/pku-zhb/wechat-ilink-cli/internal/ilink"
	"github.com/pku-zhb/wechat-ilink-cli/internal/store"
)

func TestUntrustedHostRejected(t *testing.T) {
	for _, bad := range []string{
		"http://ilinkai.weixin.qq.com",
		"https://evil-weixin.qq.com.attacker.example",
		"https://user:pass@ilinkai.weixin.qq.com",
		"https://127.0.0.1:8443",
	} {
		if config.IsTrustedWeixinURL(bad) {
			t.Fatalf("expected untrusted URL %q to be rejected", bad)
		}
	}
	if !config.IsTrustedWeixinURL("https://ilinkai.weixin.qq.com") {
		t.Fatal("expected official ilinkai.weixin.qq.com to be trusted")
	}
}

func TestEndToEndFlowAndProactiveQuotaGuard(t *testing.T) {
	var (
		mu           sync.Mutex
		sentTexts    []string
		uploadedBlob []byte
		typingCalls  int
	)

	imgKey := []byte("1234567890abcdef")
	imgPlain := []byte("FAKE_PNG_IMAGE_PAYLOAD_12345")
	imgCipher, err := crypto.EncryptAES128ECB(imgPlain, imgKey)
	if err != nil {
		t.Fatal(err)
	}
	_, b64HexKey, _ := crypto.EncodeOutboundAESKey(imgKey)

	var srvURL string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/c2c/download":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(imgCipher)
		case r.URL.Path == "/c2c/upload":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploadedBlob = raw
			mu.Unlock()
			w.Header().Set("x-encrypted-param", "enc-dl-param-1")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/ilink/bot/getuploadurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret":             0,
				"upload_full_url": srvURL + "/c2c/upload",
			})
		case r.URL.Path == "/ilink/bot/getconfig":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret":           0,
				"typing_ticket": "ticket-abc",
			})
		case r.URL.Path == "/ilink/bot/sendtyping":
			mu.Lock()
			typingCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0})
		case r.URL.Path == "/ilink/bot/sendmessage":
			var body struct {
				Msg ilink.OutboundMsg `json:"msg"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			txt := ""
			if len(body.Msg.ItemList) > 0 && body.Msg.ItemList[0].TextItem != nil {
				txt = body.Msg.ItemList[0].TextItem.Text
			} else if len(body.Msg.ItemList) > 0 && body.Msg.ItemList[0].FileItem != nil {
				txt = "FILE:" + body.Msg.ItemList[0].FileItem.FileName
			}
			sentTexts = append(sentTexts, txt)
			idx := len(sentTexts)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret":        0,
				"message_id": 9000000000000000000 + idx, // large uint64 precision check
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Route test hostname ilinkai.weixin.qq.com to the local TLS test server.
	srvAddr := strings.TrimPrefix(srv.URL, "https://")
	srvURL = "https://ilinkai.weixin.qq.com"

	tmpDir := t.TempDir()
	st, err := store.Open(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cli, err := ilink.NewClient(srvURL, "test-token", "TestAgent/0.1")
	if err != nil {
		t.Fatal(err)
	}
	// Point client transport at our in-process TLS server without weakening domain checks.
	cliTransport := srv.Client().Transport.(*http.Transport).Clone()
	cliTransport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	cliTransport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srvAddr)
	}
	cli.SetTransport(cliTransport)

	cfg := &config.Config{
		BaseURL:      srvURL,
		BotID:        "bot1@im.bot",
		OwnerID:      "owner1@im.wechat",
		StateDir:     tmpDir,
		PollSeconds:  1,
		MaxFileBytes: 5 * 1024 * 1024,
	}
	svc := &Service{
		Cfg:    cfg,
		Store:  st,
		Client: cli,
		Logger: log.New(io.Discard, "", 0),
	}

	ctx := context.Background()

	// 1. Ingest inbound voice transcript + encrypted image
	accepted, _, _, err := svc.ProcessUpdates(ctx, &ilink.GetUpdatesResp{
		GetUpdatesBuf: "cursor-1",
		Msgs: []ilink.InboundMessage{
			{
				MessageID:    "9223372036854775801",
				FromUserID:   "owner1@im.wechat",
				ToUserID:     "bot1@im.bot",
				MessageType:  1,
				CreateTimeMs: 1700000000000,
				ContextToken: "ctx-tok-1",
				ItemList: []ilink.MessageItem{
					{Type: 3, VoiceItem: &ilink.VoiceItem{Text: "帮我看一下这张截图"}},
					{Type: 2, ImageItem: &ilink.ImageItem{
						Media: &ilink.MediaRef{
							FullURL: srvURL + "/c2c/download",
							AESKey:  b64HexKey,
						},
					}},
				},
			},
		},
	})
	if err != nil || accepted != 1 {
		t.Fatalf("ProcessUpdates failed: accepted=%d err=%v", accepted, err)
	}

	msgs, err := st.ReadInbox(ctx, true, 10, true)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("ReadInbox failed: len=%d err=%v", len(msgs), err)
	}
	if msgs[0].Text != "帮我看一下这张截图" || len(msgs[0].Attachments) != 1 {
		t.Fatalf("unexpected inbox message: %+v", msgs[0])
	}
	savedImg, err := os.ReadFile(msgs[0].Attachments[0].LocalPath)
	if err != nil || string(savedImg) != string(imgPlain) {
		t.Fatalf("decrypted attachment mismatch: %v", err)
	}

	// 2. Typing indicator
	if err := svc.SendTyping(ctx, false); err != nil || typingCalls != 1 {
		t.Fatalf("SendTyping failed: calls=%d err=%v", typingCalls, err)
	}

	// 3. Outbound file encryption & upload
	docPath := filepath.Join(tmpDir, "report.pdf")
	if err := os.WriteFile(docPath, []byte("PDF_REPORT_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SendFile(ctx, docPath, false, ""); err != nil {
		t.Fatalf("SendFile failed: %v", err)
	}
	if len(uploadedBlob) == 0 || len(uploadedBlob)%16 != 0 {
		t.Fatalf("expected encrypted padded blob on CDN upload, got %d bytes", len(uploadedBlob))
	}

	// 4. Proactive 9-message quota guard: 1 already sent, send 10 more -> 8 deliver + 1 reminder + 2 held!
	for i := 0; i < 10; i++ {
		if _, err := svc.SendText(ctx, "proactive msg"); err != nil {
			t.Fatalf("SendText #%d failed: %v", i, err)
		}
	}
	sum, _ := st.Status()
	if !sum.QuotaHolding || sum.QueuedOutboxCount != 2 {
		t.Fatalf("expected quota holding with 2 queued messages, got %+v", sum)
	}

	// 5. Owner sends a 1-char wake reply -> unlocks queue (not added to inbox) and flushes the 2 held messages!
	acc2, _, woke, err := svc.ProcessUpdates(ctx, &ilink.GetUpdatesResp{
		GetUpdatesBuf: "cursor-2",
		Msgs: []ilink.InboundMessage{
			{
				MessageID:    "9223372036854775802",
				FromUserID:   "owner1@im.wechat",
				MessageType:  1,
				ContextToken: "ctx-tok-2",
				ItemList:     []ilink.MessageItem{{Type: 1, TextItem: &ilink.TextItem{Text: "1"}}},
			},
		},
	})
	if err != nil || !woke || acc2 != 0 {
		t.Fatalf("expected wake reply to unlock without inbox insert: acc=%d woke=%v err=%v", acc2, woke, err)
	}
	flushed, err := svc.FlushOutbox(ctx)
	if err != nil || flushed != 2 {
		t.Fatalf("expected 2 held messages flushed, got flushed=%d err=%v", flushed, err)
	}
}
