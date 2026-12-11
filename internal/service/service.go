package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pku-zhb/wechat-ilink-cli/internal/chunk"
	"github.com/pku-zhb/wechat-ilink-cli/internal/config"
	"github.com/pku-zhb/wechat-ilink-cli/internal/ilink"
	"github.com/pku-zhb/wechat-ilink-cli/internal/store"
)

var ErrNoContextToken = errors.New("no WeChat context_token cached yet: send one message from WeChat to the bot first")

const (
	quoteExcerptMaxRunes = 160
	quotaReminderFmt     = "微信主动消息额度已达上限，还有 %d 条新消息暂存在本地队列。回复任意字符即可继续接收（该条唤醒消息不会转给 Agent）。"
)

type Service struct {
	Cfg        *config.Config
	ConfigPath string
	Store      *store.Store
	Client     *ilink.Client
	Logger     *log.Logger
}

type SendResult struct {
	Enqueued       int      `json:"enqueued"`
	Delivered      int      `json:"delivered"`
	HeldByQuota    int      `json:"held_by_quota"`
	OutboxIDs      []string `json:"outbox_ids"`
}

func New(ctx context.Context, cfgPath string, logger *log.Logger) (*Service, error) {
	if cfgPath == "" {
		cfgPath = config.DefaultConfigPath()
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	tok, err := cfg.ResolveToken(ctx)
	if err != nil {
		return nil, err
	}
	cli, err := ilink.NewClient(cfg.BaseURL, tok, cfg.BotAgent)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.New(os.Stderr, "[wechat-ilink] ", log.LstdFlags)
	}
	return &Service{
		Cfg:        cfg,
		ConfigPath: config.ExpandHome(cfgPath),
		Store:      st,
		Client:     cli,
		Logger:     logger,
	}, nil
}

func (s *Service) Close() error {
	if s.Store != nil {
		return s.Store.Close()
	}
	return nil
}

func randomID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func deterministicInboxID(botID, ownerID, msgID string) string {
	sum := sha256.Sum256([]byte("weixin/" + botID + "/" + ownerID + "/" + msgID))
	return hex.EncodeToString(sum[:16])
}

func IsImageFileName(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
		return true
	default:
		return false
	}
}

func (s *Service) SendText(ctx context.Context, text string) (*SendResult, error) {
	chunks := chunk.SplitUTF8(text, chunk.DefaultMaxBytes)
	if len(chunks) == 0 {
		return nil, errors.New("message text is empty")
	}
	nowMs := time.Now().UnixMilli()
	items := make([]store.OutboxItem, 0, len(chunks))
	ids := make([]string, 0, len(chunks))
	for _, part := range chunks {
		id := randomID()
		ids = append(ids, id)
		items = append(items, store.OutboxItem{
			ID:        id,
			Kind:      "text",
			Text:      part,
			Status:    "queued",
			CreatedMs: nowMs,
		})
	}
	if err := s.Store.EnqueueOutbox(items); err != nil {
		return nil, err
	}
	delivered, err := s.FlushOutbox(ctx)
	if err != nil {
		return nil, err
	}
	st, _ := s.Store.Status()
	return &SendResult{
		Enqueued:    len(items),
		Delivered:   delivered,
		HeldByQuota: st.QueuedOutboxCount,
		OutboxIDs:   ids,
	}, nil
}

func (s *Service) SendFile(ctx context.Context, filePath string, forceImage bool, caption string) (*SendResult, error) {
	cleanPath := config.ExpandHome(filePath)
	info, err := os.Stat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", cleanPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", cleanPath)
	}
	if info.Size() <= 0 {
		return nil, fmt.Errorf("%s is empty", cleanPath)
	}
	if info.Size() > s.Cfg.MaxFileBytes {
		return nil, fmt.Errorf("file size %d exceeds max_file_bytes (%d)", info.Size(), s.Cfg.MaxFileBytes)
	}
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		absPath = cleanPath
	}
	kind := "file"
	if forceImage || IsImageFileName(info.Name()) {
		kind = "image"
	}

	nowMs := time.Now().UnixMilli()
	var items []store.OutboxItem
	var ids []string

	fileID := randomID()
	ids = append(ids, fileID)
	items = append(items, store.OutboxItem{
		ID:        fileID,
		Kind:      kind,
		FilePath:  absPath,
		FileName:  info.Name(),
		Status:    "queued",
		CreatedMs: nowMs,
	})

	if strings.TrimSpace(caption) != "" {
		for _, part := range chunk.SplitUTF8(caption, chunk.DefaultMaxBytes) {
			cid := randomID()
			ids = append(ids, cid)
			items = append(items, store.OutboxItem{
				ID:        cid,
				Kind:      "text",
				Text:      part,
				Status:    "queued",
				CreatedMs: nowMs,
			})
		}
	}

	if err := s.Store.EnqueueOutbox(items); err != nil {
		return nil, err
	}
	delivered, err := s.FlushOutbox(ctx)
	if err != nil {
		return nil, err
	}
	st, _ := s.Store.Status()
	return &SendResult{
		Enqueued:    len(items),
		Delivered:   delivered,
		HeldByQuota: st.QueuedOutboxCount,
		OutboxIDs:   ids,
	}, nil
}

func (s *Service) SendTyping(ctx context.Context, cancel bool) error {
	ctxTok := s.Store.GetMeta(store.MetaContextToken)
	ticket := s.Store.GetMeta(store.MetaTypingTicket)
	if ticket == "" {
		resp, err := s.Client.GetConfig(ctx, s.Cfg.OwnerID, ctxTok)
		if err != nil {
			return fmt.Errorf("getconfig for typing_ticket: %w", err)
		}
		ticket = strings.TrimSpace(resp.TypingTicket)
		if ticket == "" {
			return errors.New("server returned empty typing_ticket")
		}
		_ = s.Store.SetMeta(store.MetaTypingTicket, ticket)
	}

	if err := s.Client.SendTyping(ctx, s.Cfg.OwnerID, ticket, cancel); err != nil {
		// Refresh cached ticket once if expired.
		resp, cfgErr := s.Client.GetConfig(ctx, s.Cfg.OwnerID, ctxTok)
		if cfgErr != nil || strings.TrimSpace(resp.TypingTicket) == "" {
			return err
		}
		ticket = strings.TrimSpace(resp.TypingTicket)
		_ = s.Store.SetMeta(store.MetaTypingTicket, ticket)
		return s.Client.SendTyping(ctx, s.Cfg.OwnerID, ticket, cancel)
	}
	return nil
}

func (s *Service) FlushOutbox(ctx context.Context) (int, error) {
	delivered := 0
	err := s.Store.WithDeliveryLock(func() error {
		ctxTok := s.Store.GetMeta(store.MetaContextToken)
		if ctxTok == "" {
			_, pending, _ := s.Store.NextQueuedOutbox()
			if pending > 0 {
				return ErrNoContextToken
			}
			return nil
		}

		for {
			item, pending, err := s.Store.NextQueuedOutbox()
			if err != nil {
				return err
			}
			if item == nil {
				return nil
			}
			posts, holding, _ := s.Store.QuotaState()
			if holding {
				return nil
			}
			if posts >= store.QuotaLimitBeforeReminder {
				return s.sendQuotaReminder(ctx, ctxTok, pending)
			}

			var msgItem ilink.MessageItem
			if item.Kind == "text" {
				msgItem = ilink.MessageItem{
					Type:     1,
					TextItem: &ilink.TextItem{Text: item.Text},
				}
			} else {
				raw, readErr := os.ReadFile(item.FilePath)
				if readErr != nil {
					_ = s.Store.MarkOutboxStatus(item.ID, "rejected", "file_read_error", 0)
					return fmt.Errorf("read outbound file %s: %w", item.FilePath, readErr)
				}
				if int64(len(raw)) > s.Cfg.MaxFileBytes {
					_ = s.Store.MarkOutboxStatus(item.ID, "rejected", "file_too_large", 0)
					return fmt.Errorf("outbound file %s exceeds max_file_bytes", item.FilePath)
				}
				upItem, upErr := s.Client.UploadMedia(ctx, s.Cfg.OwnerID, raw, item.FileName, item.Kind == "image")
				if upErr != nil {
					return fmt.Errorf("upload media %s: %w", item.FileName, upErr)
				}
				msgItem = upItem
			}

			// Mark 'posting' prior to network send to prevent blind duplicate delivery on hard crash.
			if err := s.Store.MarkOutboxStatus(item.ID, "posting", "", 0); err != nil {
				return err
			}
			clientID := "wx-ilink:" + item.ID
			resp, sendErr := s.Client.SendMessage(ctx, s.Cfg.OwnerID, clientID, ctxTok, msgItem)
			if sendErr != nil {
				var apiErr *ilink.APIError
				if errors.As(sendErr, &apiErr) && apiErr.IsQuotaExhausted() {
					_ = s.Store.MarkOutboxStatus(item.ID, "queued", "", 0)
					_ = s.Store.SetMeta(store.MetaQuotaHold, "1")
					s.Logger.Printf("proactive quota exhausted (ret=-2); holding %d message(s) until next inbound", pending)
					return nil
				}
				status := "uncertain"
				if errors.As(sendErr, &apiErr) {
					status = "rejected"
				}
				_ = s.Store.MarkOutboxStatus(item.ID, status, sendErr.Error(), 0)
				return sendErr
			}

			nowMs := time.Now().UnixMilli()
			if err := s.Store.MarkOutboxStatus(item.ID, "sent", "", nowMs); err != nil {
				return err
			}
			if err := s.Store.NoteOutboundPost(nowMs); err != nil {
				return err
			}
			if item.Kind == "text" {
				if resp != nil && string(resp.MessageID) != "" {
					s.Store.RememberMessage(string(resp.MessageID), item.Text, nowMs)
				}
				s.Store.RememberMessage(clientID, item.Text, nowMs)
				s.Store.RememberMessage(item.ID, item.Text, nowMs)
			} else {
				label := fmt.Sprintf("[%s: %s]", item.Kind, item.FileName)
				if resp != nil && string(resp.MessageID) != "" {
					s.Store.RememberMessage(string(resp.MessageID), label, nowMs)
				}
				s.Store.RememberMessage(clientID, label, nowMs)
			}
			delivered++
		}
	})
	return delivered, err
}

func (s *Service) sendQuotaReminder(ctx context.Context, ctxTok string, pending int) error {
	nowMs := time.Now().UnixMilli()
	if nowMs < s.Store.GetMetaInt64(store.MetaReminderRetryMs) {
		return nil
	}
	clientID := "wx-ilink:reminder:" + randomID()
	reminder := fmt.Sprintf(quotaReminderFmt, pending)
	_, err := s.Client.SendMessage(ctx, s.Cfg.OwnerID, clientID, ctxTok, ilink.MessageItem{
		Type:     1,
		TextItem: &ilink.TextItem{Text: reminder},
	})
	if err != nil {
		var apiErr *ilink.APIError
		if errors.As(err, &apiErr) && apiErr.IsQuotaExhausted() {
			_ = s.Store.SetMeta(store.MetaQuotaHold, "1")
			return nil
		}
		_ = s.Store.SetMetaInt64(store.MetaReminderRetryMs, nowMs+30_000)
		return err
	}
	_ = s.Store.NoteOutboundPost(nowMs)
	_ = s.Store.SetMeta(store.MetaQuotaHold, "1")
	_ = s.Store.SetMeta(store.MetaQuotaReminded, "1")
	return nil
}

func (s *Service) ProcessUpdates(ctx context.Context, resp *ilink.GetUpdatesResp) (accepted int, latestID string, wokeQuota bool, err error) {
	if resp == nil {
		return 0, "", false, nil
	}
	nowMs := time.Now().UnixMilli()
	_ = s.Store.SetMetaInt64(store.MetaLastPollMs, nowMs)

	for _, m := range resp.Msgs {
		if m.FromUserID != s.Cfg.OwnerID || m.MessageType != 1 || m.GroupID != "" {
			continue
		}
		if m.ToUserID != "" && m.ToUserID != s.Cfg.BotID {
			continue
		}
		rawID := strings.TrimSpace(string(m.MessageID))
		if rawID == "" {
			rawID = strings.TrimSpace(m.ClientID)
		}
		if rawID == "" {
			continue
		}

		woke, noteErr := s.Store.NoteInbound(m.ContextToken, nowMs)
		if noteErr != nil {
			return accepted, latestID, wokeQuota, noteErr
		}
		if woke {
			wokeQuota = true
			s.Logger.Printf("owner inbound reply unlocked held proactive outbox queue")
			continue
		}

		dedupID := deterministicInboxID(s.Cfg.BotID, s.Cfg.OwnerID, rawID)
		if s.Store.HasInboxID(dedupID) {
			continue
		}

		createdMs := m.CreateTimeMs
		if createdMs <= 0 {
			createdMs = nowMs
		}

		var texts []string
		var atts []store.Attachment
		kind := "text"
		quote := s.resolveQuote(m.RefMsg, m.ReferMsg)

		for idx, it := range m.ItemList {
			if quote == "" {
				quote = s.resolveQuote(it.RefMsg, it.ReferMsg)
			}
			switch it.Type {
			case 1:
				if it.TextItem != nil && strings.TrimSpace(it.TextItem.Text) != "" {
					texts = append(texts, strings.TrimSpace(it.TextItem.Text))
				}
			case 3:
				kind = "voice"
				if it.VoiceItem != nil && strings.TrimSpace(it.VoiceItem.Text) != "" {
					texts = append(texts, strings.TrimSpace(it.VoiceItem.Text))
				} else {
					texts = append(texts, "[语音消息：微信服务端未返回转写文本]")
				}
			case 2, 4, 5:
				att := s.saveInboundAttachment(ctx, rawID, idx, it)
				atts = append(atts, att)
				if kind == "text" {
					kind = att.Kind
				}
			default:
				texts = append(texts, fmt.Sprintf("[暂不支持的微信消息项 type=%d]", it.Type))
			}
		}

		fullText := strings.Join(texts, "\n")
		if fullText == "" && len(atts) == 0 && quote == "" {
			continue
		}
		inserted, insErr := s.Store.InsertInbox(store.InboxMessage{
			ID:          dedupID,
			WeixinMsgID: rawID,
			SenderID:    m.FromUserID,
			Kind:        kind,
			Text:        fullText,
			Quote:       quote,
			Attachments: atts,
			CreatedMs:   createdMs,
			Status:      "unread",
		})
		if insErr != nil {
			return accepted, latestID, wokeQuota, insErr
		}
		if inserted {
			accepted++
			latestID = dedupID
		}
	}

	if resp.GetUpdatesBuf != "" {
		if err := s.Store.SetMeta(store.MetaCursor, resp.GetUpdatesBuf); err != nil {
			return accepted, latestID, wokeQuota, err
		}
	}
	_ = s.Store.SetMeta(store.MetaLastError, "")
	return accepted, latestID, wokeQuota, nil
}

func (s *Service) saveInboundAttachment(ctx context.Context, msgID string, index int, it ilink.MessageItem) store.Attachment {
	var (
		media            *ilink.MediaRef
		hexKey           string
		rawName          string
		kind             string
		allowUnencrypted bool
	)
	switch it.Type {
	case 2:
		kind = "image"
		rawName = "image.jpg"
		allowUnencrypted = true
		if it.ImageItem != nil {
			media = it.ImageItem.Media
			hexKey = it.ImageItem.AESKey
		}
	case 4:
		kind = "file"
		rawName = "attachment.bin"
		if it.FileItem != nil {
			media = it.FileItem.Media
			hexKey = it.FileItem.AESKey
			if strings.TrimSpace(it.FileItem.FileName) != "" {
				rawName = it.FileItem.FileName
			}
		}
	case 5:
		kind = "video"
		rawName = "video.mp4"
		if it.VideoItem != nil {
			media = it.VideoItem.Media
			hexKey = it.VideoItem.AESKey
		}
	}

	safeBase := sanitizeFilename(rawName)
	data, err := s.Client.DownloadMedia(ctx, media, hexKey, allowUnencrypted, s.Cfg.MaxFileBytes)
	if err != nil {
		var pending *store.PendingMedia
		if media != nil && (media.FullURL != "" || media.EncryptQueryParam != "") {
			pending = &store.PendingMedia{
				FullURL:           media.FullURL,
				EncryptQueryParam: media.EncryptQueryParam,
				MediaAESKey:       media.AESKey,
				HexKey:            hexKey,
				AllowUnencrypted:  allowUnencrypted,
			}
		}
		return store.Attachment{
			Kind:     kind,
			FileName: safeBase,
			Error:    err.Error(),
			Pending:  pending,
		}
	}
	return s.writeAttachmentFile(msgID, index, kind, safeBase, data)
}

func (s *Service) writeAttachmentFile(msgID string, index int, kind, safeBase string, data []byte) store.Attachment {
	dayDir := filepath.Join(s.Store.StateDir(), "media", time.Now().UTC().Format("2006-01-02"))
	if mkErr := os.MkdirAll(dayDir, 0o700); mkErr != nil {
		return store.Attachment{
			Kind:     kind,
			FileName: safeBase,
			Error:    mkErr.Error(),
		}
	}
	prefix := sanitizeFilename(msgID)
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	dest := uniqueFilePath(dayDir, fmt.Sprintf("%s_%d_%s", prefix, index, safeBase))
	tmp := dest + ".partial"
	if wErr := os.WriteFile(tmp, data, 0o600); wErr != nil {
		return store.Attachment{Kind: kind, FileName: safeBase, Error: wErr.Error()}
	}
	if rErr := os.Rename(tmp, dest); rErr != nil {
		_ = os.Remove(tmp)
		return store.Attachment{Kind: kind, FileName: safeBase, Error: rErr.Error()}
	}
	return store.Attachment{
		Kind:      kind,
		FileName:  safeBase,
		LocalPath: dest,
		SizeBytes: int64(len(data)),
	}
}

func (s *Service) RetryPendingAttachments(ctx context.Context) int {
	rows, err := s.Store.PendingAttachmentRows(10)
	if err != nil || len(rows) == 0 {
		return 0
	}
	recovered := 0
	for _, row := range rows {
		changed := false
		for i, att := range row.Attachments {
			if att.Pending == nil {
				continue
			}
			ref := &ilink.MediaRef{
				FullURL:           att.Pending.FullURL,
				EncryptQueryParam: att.Pending.EncryptQueryParam,
				AESKey:            att.Pending.MediaAESKey,
			}
			data, dlErr := s.Client.DownloadMedia(ctx, ref, att.Pending.HexKey, att.Pending.AllowUnencrypted, s.Cfg.MaxFileBytes)
			if dlErr != nil {
				att.Error = dlErr.Error()
				row.Attachments[i] = att
				changed = true
				continue
			}
			saved := s.writeAttachmentFile(row.WeixinMsgID, i, att.Kind, sanitizeFilename(att.FileName), data)
			if saved.Error == "" {
				row.Attachments[i] = saved
				recovered++
				changed = true
			}
		}
		if changed {
			_ = s.Store.UpdateAttachments(row.Seq, row.Attachments)
		}
	}
	return recovered
}

func sanitizeFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	base = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == 0 || r < 32 {
			return '_'
		}
		return r
	}, base)
	if base == "" || base == "." || base == ".." {
		return "attachment.bin"
	}
	return base
}

func uniqueFilePath(dir, name string) string {
	cand := filepath.Join(dir, name)
	if _, err := os.Stat(cand); os.IsNotExist(err) {
		return cand
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		cand = filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}

func (s *Service) resolveQuote(refs ...*ilink.RefMessage) string {
	var ref *ilink.RefMessage
	for _, cand := range refs {
		if cand != nil {
			ref = cand
			break
		}
	}
	if ref == nil {
		return ""
	}
	for _, id := range []string{string(ref.MessageID), string(ref.MsgID), string(ref.SvrID), ref.ClientID} {
		if txt := s.Store.LookupMessage(id); txt != "" {
			return truncateExcerpt(txt)
		}
	}
	if ref.MessageItem != nil && ref.MessageItem.TextItem != nil && strings.TrimSpace(ref.MessageItem.TextItem.Text) != "" {
		return truncateExcerpt(ref.MessageItem.TextItem.Text)
	}
	for _, it := range ref.ItemList {
		if it.TextItem != nil && strings.TrimSpace(it.TextItem.Text) != "" {
			return truncateExcerpt(it.TextItem.Text)
		}
	}
	for _, inline := range []string{ref.Content, ref.Title} {
		if strings.TrimSpace(inline) != "" {
			return truncateExcerpt(inline)
		}
	}
	if ref.CreateTimeMs > 0 {
		ts := ref.CreateTimeMs
		if ts < 1_000_000_000_000 {
			ts *= 1000
		}
		if txt := s.Store.LookupMessageByTime(ts, 10_000); txt != "" {
			return truncateExcerpt(txt)
		}
	}
	return "[引用消息]"
}

func truncateExcerpt(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if utf8.RuneCountInString(s) <= quoteExcerptMaxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:quoteExcerptMaxRunes]) + "…"
}

func (s *Service) RunDaemon(ctx context.Context) error {
	var healthSrv *http.Server
	if addr := strings.TrimSpace(s.Cfg.HealthListen); addr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			st, err := s.Store.Status()
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": st.LastError == "", "status": st})
		})
		healthSrv = &http.Server{
			Addr:              addr,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			s.Logger.Printf("health endpoint listening on http://%s/health", addr)
			if err := healthSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.Logger.Printf("health server error: %v", err)
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = healthSrv.Shutdown(shutCtx)
		}()
	}

	_ = s.Client.NotifyStart(ctx)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Client.NotifyStop(stopCtx)
	}()

	_, _ = s.FlushOutbox(ctx)

	var lastHookAt time.Time
	var pendingHook bool
	var lastHookID string

	fireHookIfDue := func(force bool) {
		hookCmd := strings.TrimSpace(s.Cfg.OnMessage)
		if hookCmd == "" || !pendingHook {
			return
		}
		cooldown := time.Duration(s.Cfg.HookCooldown) * time.Second
		if !force && cooldown > 0 && time.Since(lastHookAt) < cooldown {
			return
		}
		st, err := s.Store.Status()
		if err != nil || st.UnreadCount == 0 {
			pendingHook = false
			return
		}
		pendingHook = false
		lastHookAt = time.Now()
		idCopy := lastHookID
		unreadCopy := st.UnreadCount
		go s.runOnMessageHook(hookCmd, unreadCopy, idCopy)
	}

	s.Logger.Printf("daemon started for bot=%s owner=%s poll=%ds", s.Cfg.BotID, s.Cfg.OwnerID, s.Cfg.PollSeconds)

	for {
		if ctx.Err() != nil {
			s.Logger.Printf("daemon shutting down cleanly")
			return nil
		}
		fireHookIfDue(false)

		cursor := s.Store.GetMeta(store.MetaCursor)
		resp, err := s.Client.GetUpdates(ctx, cursor)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			_ = s.Store.SetMeta(store.MetaLastError, err.Error())
			s.Logger.Printf("poll error: %v", err)
			sleepDur := time.Duration(s.Cfg.PollSeconds) * time.Second
			var apiErr *ilink.APIError
			if errors.As(err, &apiErr) && apiErr.IsSessionExpired() {
				sleepDur = 60 * time.Second
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(sleepDur):
			}
			continue
		}

		accepted, latestID, wokeQuota, procErr := s.ProcessUpdates(ctx, resp)
		if procErr != nil {
			_ = s.Store.SetMeta(store.MetaLastError, procErr.Error())
			s.Logger.Printf("process updates error: %v", procErr)
		}
		if wokeQuota {
			if n, flushErr := s.FlushOutbox(ctx); flushErr != nil {
				s.Logger.Printf("outbox flush after quota wake failed: %v", flushErr)
			} else if n > 0 {
				s.Logger.Printf("flushed %d held message(s) after owner wake", n)
			}
		}
		if accepted > 0 {
			s.Logger.Printf("persisted %d inbound message(s) (latest=%s)", accepted, latestID)
			if _, flushErr := s.FlushOutbox(ctx); flushErr != nil && !errors.Is(flushErr, ErrNoContextToken) {
				s.Logger.Printf("outbox flush warning: %v", flushErr)
			}
			pendingHook = true
			lastHookID = latestID
			fireHookIfDue(false)
		} else if s.Store.HasPendingAttachments() {
			if n := s.RetryPendingAttachments(ctx); n > 0 {
				s.Logger.Printf("recovered %d pending inbound attachment(s)", n)
			}
		}
	}
}

func (s *Service) runOnMessageHook(hookCmd string, unreadCount int, latestID string) {
	hookCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(hookCtx, "sh", "-c", hookCmd)
	cmd.Env = append(os.Environ(),
		"WECHAT_UNREAD_COUNT="+strconv.Itoa(unreadCount),
		"WECHAT_LATEST_ID="+latestID,
		"WECHAT_CONFIG="+s.ConfigPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.Logger.Printf("on_message hook failed: %v (output: %s)", err, strings.TrimSpace(string(out)))
		return
	}
	s.Logger.Printf("on_message hook executed (unread=%d)", unreadCount)
}
