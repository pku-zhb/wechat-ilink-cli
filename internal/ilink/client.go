package ilink

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pku-zhb/wechat-ilink-cli/internal/config"
	"github.com/pku-zhb/wechat-ilink-cli/internal/crypto"
)

const (
	ChannelVersion        = "2.4.10"
	AppID                 = "bot"
	AppClientVersion      = (2 << 16) | (4 << 8) | 10 // 0x0002040a = 132106
	DefaultBotType        = "3"
	DefaultCDNBaseURL     = "https://novac2c.cdn.weixin.qq.com"
	cdnPreferHost         = "novac2c.cdn.weixin.qq.com"
	cdnCMIECS             = "120.241.0.0/16"
	cdnMaxRetries         = 3
	MaxAPIResponseBytes   = 4 * 1024 * 1024
	QuotaRejectedRetCode  = -2
	SessionExpiredRetCode = -14
)

type APIError struct {
	Endpoint string
	Ret      int
	ErrCode  int
	ErrMsg   string
}

func (e *APIError) Error() string {
	if e.ErrMsg != "" {
		return fmt.Sprintf("ilink %s rejected (ret=%d errcode=%d): %s", e.Endpoint, e.Ret, e.ErrCode, e.ErrMsg)
	}
	return fmt.Sprintf("ilink %s rejected (ret=%d errcode=%d)", e.Endpoint, e.Ret, e.ErrCode)
}

func (e *APIError) IsQuotaExhausted() bool {
	return e.Ret == QuotaRejectedRetCode || e.ErrCode == QuotaRejectedRetCode
}

func (e *APIError) IsSessionExpired() bool {
	return e.Ret == SessionExpiredRetCode || e.ErrCode == SessionExpiredRetCode
}

// FlexibleID unmarshals either a JSON string or a JSON integer (lossless uint64/int64) into string.
type FlexibleID string

func (f *FlexibleID) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*f = FlexibleID(s)
		return nil
	}
	*f = FlexibleID(string(trimmed))
	return nil
}

type BaseInfo struct {
	ChannelVersion string `json:"channel_version"`
	BotAgent       string `json:"bot_agent"`
}

type MediaRef struct {
	FullURL           string `json:"full_url,omitempty"`
	EncryptQueryParam string `json:"encrypt_query_param,omitempty"`
	AESKey            string `json:"aes_key,omitempty"`
	EncryptType       int    `json:"encrypt_type,omitempty"`
}

type TextItem struct {
	Text string `json:"text"`
}

type VoiceItem struct {
	Media *MediaRef `json:"media,omitempty"`
	Text  string    `json:"text,omitempty"`
}

type ImageItem struct {
	Media   *MediaRef `json:"media,omitempty"`
	AESKey  string    `json:"aeskey,omitempty"`
	MidSize int       `json:"mid_size,omitempty"`
}

type FileItem struct {
	Media    *MediaRef `json:"media,omitempty"`
	AESKey   string    `json:"aeskey,omitempty"`
	FileName string    `json:"file_name,omitempty"`
	Len      string    `json:"len,omitempty"`
}

type VideoItem struct {
	Media  *MediaRef `json:"media,omitempty"`
	AESKey string    `json:"aeskey,omitempty"`
}

type RefMessage struct {
	MessageID    FlexibleID    `json:"message_id,omitempty"`
	MsgID        FlexibleID    `json:"msg_id,omitempty"`
	SvrID        FlexibleID    `json:"svr_id,omitempty"`
	ClientID     string        `json:"client_id,omitempty"`
	Title        string        `json:"title,omitempty"`
	Content      string        `json:"content,omitempty"`
	CreateTimeMs int64         `json:"create_time_ms,omitempty"`
	MessageItem  *MessageItem  `json:"message_item,omitempty"`
	ItemList     []MessageItem `json:"item_list,omitempty"`
}

type MessageItem struct {
	Type      int         `json:"type"`
	TextItem  *TextItem   `json:"text_item,omitempty"`
	ImageItem *ImageItem  `json:"image_item,omitempty"`
	VoiceItem *VoiceItem  `json:"voice_item,omitempty"`
	FileItem  *FileItem   `json:"file_item,omitempty"`
	VideoItem *VideoItem  `json:"video_item,omitempty"`
	RefMsg    *RefMessage `json:"ref_msg,omitempty"`
	ReferMsg  *RefMessage `json:"refer_msg,omitempty"`
}

type InboundMessage struct {
	MessageID    FlexibleID    `json:"message_id"`
	ClientID     string        `json:"client_id"`
	FromUserID   string        `json:"from_user_id"`
	ToUserID     string        `json:"to_user_id"`
	GroupID      string        `json:"group_id"`
	MessageType  int           `json:"message_type"`
	CreateTimeMs int64         `json:"create_time_ms"`
	ContextToken string        `json:"context_token"`
	ItemList     []MessageItem `json:"item_list"`
	RefMsg       *RefMessage   `json:"ref_msg,omitempty"`
	ReferMsg     *RefMessage   `json:"refer_msg,omitempty"`
}

type GetUpdatesResp struct {
	Ret           int              `json:"ret"`
	ErrCode       int              `json:"errcode"`
	ErrMsg        string           `json:"errmsg"`
	Msgs          []InboundMessage `json:"msgs"`
	GetUpdatesBuf string           `json:"get_updates_buf"`
}

type OutboundMsg struct {
	FromUserID   string        `json:"from_user_id"`
	ToUserID     string        `json:"to_user_id"`
	ClientID     string        `json:"client_id"`
	MessageType  int           `json:"message_type"`
	MessageState int           `json:"message_state"`
	ContextToken string        `json:"context_token"`
	ItemList     []MessageItem `json:"item_list"`
}

type SendMessageResp struct {
	Ret       int        `json:"ret"`
	ErrCode   int        `json:"errcode"`
	ErrMsg    string     `json:"errmsg"`
	MessageID FlexibleID `json:"message_id"`
}

type GetConfigResp struct {
	Ret          int    `json:"ret"`
	ErrCode      int    `json:"errcode"`
	ErrMsg       string `json:"errmsg"`
	TypingTicket string `json:"typing_ticket"`
}

type getUploadURLResp struct {
	Ret             int    `json:"ret"`
	ErrCode         int    `json:"errcode"`
	ErrMsg          string `json:"errmsg"`
	UploadFullURL   string `json:"upload_full_url"`
	UploadParam     string `json:"upload_param"`
}

type QRCodeResponse struct {
	Ret              int    `json:"ret"`
	ErrCode          int    `json:"errcode"`
	ErrMsg           string `json:"errmsg"`
	QRCode           string `json:"qrcode"`
	QRCodeImgContent string `json:"qrcode_img_content"`
}

type QRStatusResponse struct {
	Ret          int    `json:"ret"`
	ErrCode      int    `json:"errcode"`
	ErrMsg       string `json:"errmsg"`
	Status       string `json:"status"`
	BotToken     string `json:"bot_token"`
	ILinkBotID   string `json:"ilink_bot_id"`
	ILinkUserID  string `json:"ilink_user_id"`
	BaseURL      string `json:"baseurl"`
	RedirectHost string `json:"redirect_host"`
}

type Client struct {
	baseURL    string
	token      string
	botAgent   string
	httpClient *http.Client

	cdnMu      sync.Mutex
	cdnIPs     []string
	cdnExpires time.Time
	cdnNext    uint32
}

// ParseDoHIPv4 extracts global IPv4 A records from a DNSPod JSON DoH response.
func ParseDoHIPv4(body []byte) []string {
	var payload struct {
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return nil
	}
	var ips []string
	for _, a := range payload.Answer {
		if a.Type != 1 {
			continue
		}
		ip := net.ParseIP(strings.TrimSpace(a.Data))
		if ip4 := ip.To4(); ip4 != nil && ip4.IsGlobalUnicast() && !ip4.IsPrivate() {
			s := ip4.String()
			dup := false
			for _, ex := range ips {
				if ex == s {
					dup = true
					break
				}
			}
			if !dup {
				ips = append(ips, s)
			}
		}
	}
	return ips
}

func (c *Client) resolveCDNIPs(ctx context.Context) []string {
	c.cdnMu.Lock()
	defer c.cdnMu.Unlock()
	if time.Now().Before(c.cdnExpires) {
		return c.cdnIPs
	}
	dohClient := &http.Client{
		Timeout:   2500 * time.Millisecond,
		Transport: &http.Transport{},
	}
	query := "?name=" + cdnPreferHost + "&type=A&edns_client_subnet=" + url.QueryEscape(cdnCMIECS)
	for _, ep := range []string{"https://1.12.12.12/resolve", "https://120.53.53.53/resolve"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep+query, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/dns-json")
		resp, err := dohClient.Do(req)
		if err != nil {
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			if ips := ParseDoHIPv4(raw); len(ips) > 0 {
				c.cdnIPs = ips
				c.cdnExpires = time.Now().Add(5 * time.Minute)
				return ips
			}
		}
	}
	c.cdnIPs = nil
	c.cdnExpires = time.Now().Add(30 * time.Second)
	return nil
}

func NewClient(baseURL, token, botAgent string) (*Client, error) {
	if baseURL == "" {
		baseURL = config.DefaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if !config.IsTrustedWeixinURL(baseURL) {
		return nil, fmt.Errorf("untrusted iLink base_url %q", baseURL)
	}
	if strings.TrimSpace(botAgent) == "" {
		botAgent = "WeChatILinkCLI/0.1.0"
	}
	baseDialer := &net.Dialer{
		Timeout:   6 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	cli := &Client{
		baseURL:  baseURL,
		token:    strings.TrimSpace(token),
		botAgent: botAgent,
	}
	// Resolve novac2c.cdn.weixin.qq.com via China Mobile ECS so overseas clouds avoid China Telecom 163 evening packet loss.
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, port, err := net.SplitHostPort(addr); err == nil && strings.EqualFold(host, cdnPreferHost) {
				if ips := cli.resolveCDNIPs(ctx); len(ips) > 0 {
					start := int(atomic.AddUint32(&cli.cdnNext, 1) - 1)
					tries := 2
					if len(ips) < tries {
						tries = len(ips)
					}
					for i := 0; i < tries; i++ {
						ip := ips[(start+i)%len(ips)]
						if conn, dErr := baseDialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip, port)); dErr == nil {
							return conn, nil
						}
					}
				}
			}
			return baseDialer.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   6 * time.Second,
		ResponseHeaderTimeout: 45 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          10,
	}
	cli.httpClient = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return cli, nil
}

// SetTransport overrides the underlying HTTP RoundTripper (used by TLS unit tests)
// while keeping HTTP redirects strictly disabled.
func (c *Client) SetTransport(rt http.RoundTripper) {
	c.httpClient.Transport = rt
}

func (c *Client) baseInfo() BaseInfo {
	return BaseInfo{
		ChannelVersion: ChannelVersion,
		BotAgent:       c.botAgent,
	}
}

func randomWechatUIN() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	v := binary.BigEndian.Uint32(b[:])
	return base64.StdEncoding.EncodeToString([]byte(strconv.FormatUint(uint64(v), 10)))
}

func setCommonHeaders(h http.Header) {
	h.Set("iLink-App-Id", AppID)
	h.Set("iLink-App-ClientVersion", strconv.Itoa(AppClientVersion))
}

func (c *Client) postJSON(ctx context.Context, endpoint string, payload map[string]any, timeout time.Duration, out any) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bodyMap := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		bodyMap[k] = v
	}
	bodyMap["base_info"] = c.baseInfo()

	rawReq, err := json.Marshal(bodyMap)
	if err != nil {
		return fmt.Errorf("marshal %s request: %w", endpoint, err)
	}

	fullURL := c.baseURL + "/ilink/bot/" + strings.TrimLeft(endpoint, "/")
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, fullURL, bytes.NewReader(rawReq))
	if err != nil {
		return err
	}
	setCommonHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("AuthorizationType", "ilink_bot_token")
	req.Header.Set("X-WECHAT-UIN", randomWechatUIN())
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, MaxAPIResponseBytes+1))
	if err != nil {
		return err
	}
	if len(rawResp) > MaxAPIResponseBytes {
		return fmt.Errorf("ilink %s response exceeded %d bytes", endpoint, MaxAPIResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ilink %s HTTP %d", endpoint, resp.StatusCode)
	}
	if len(bytes.TrimSpace(rawResp)) == 0 {
		return nil
	}

	var env struct {
		Ret     int    `json:"ret"`
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(rawResp, &env); err != nil {
		return fmt.Errorf("decode %s response: %w", endpoint, err)
	}
	if env.Ret != 0 || env.ErrCode != 0 {
		return &APIError{
			Endpoint: endpoint,
			Ret:      env.Ret,
			ErrCode:  env.ErrCode,
			ErrMsg:   env.ErrMsg,
		}
	}
	if out != nil {
		if err := json.Unmarshal(rawResp, out); err != nil {
			return fmt.Errorf("unmarshal %s payload: %w", endpoint, err)
		}
	}
	return nil
}

func (c *Client) getJSON(ctx context.Context, baseURL, endpointWithQuery string, timeout time.Duration, out any) error {
	if !config.IsTrustedWeixinURL(baseURL) {
		return fmt.Errorf("untrusted iLink URL %q", baseURL)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullURL := strings.TrimRight(baseURL, "/") + "/ilink/bot/" + strings.TrimLeft(endpointWithQuery, "/")
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fullURL, nil)
	if err != nil {
		return err
	}
	setCommonHeaders(req.Header)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, MaxAPIResponseBytes+1))
	if err != nil {
		return err
	}
	if len(rawResp) > MaxAPIResponseBytes {
		return fmt.Errorf("ilink GET response exceeded %d bytes", MaxAPIResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ilink GET HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(rawResp, out); err != nil {
		return fmt.Errorf("decode GET response: %w", err)
	}
	return nil
}

func (c *Client) GetBotQRCode(ctx context.Context, botType string) (*QRCodeResponse, error) {
	if strings.TrimSpace(botType) == "" {
		botType = DefaultBotType
	}
	var out QRCodeResponse
	q := url.Values{}
	q.Set("bot_type", botType)
	if err := c.getJSON(ctx, c.baseURL, "get_bot_qrcode?"+q.Encode(), 15*time.Second, &out); err != nil {
		return nil, err
	}
	if out.QRCode == "" || out.QRCodeImgContent == "" {
		return nil, errors.New("ilink get_bot_qrcode returned empty qrcode")
	}
	return &out, nil
}

func (c *Client) GetQRCodeStatus(ctx context.Context, pollBaseURL, qrcode string) (*QRStatusResponse, error) {
	if pollBaseURL == "" {
		pollBaseURL = c.baseURL
	}
	var out QRStatusResponse
	q := url.Values{}
	q.Set("qrcode", qrcode)
	err := c.getJSON(ctx, pollBaseURL, "get_qrcode_status?"+q.Encode(), 36*time.Second, &out)
	if err != nil {
		if isTimeoutError(err) && ctx.Err() == nil {
			return &QRStatusResponse{Status: "wait"}, nil
		}
		return nil, err
	}
	if out.Status == "" {
		out.Status = "wait"
	}
	return &out, nil
}

func (c *Client) NotifyStart(ctx context.Context) error {
	return c.postJSON(ctx, "msg/notifystart", map[string]any{}, 10*time.Second, nil)
}

func (c *Client) NotifyStop(ctx context.Context) error {
	return c.postJSON(ctx, "msg/notifystop", map[string]any{}, 10*time.Second, nil)
}

func (c *Client) GetUpdates(ctx context.Context, cursor string) (*GetUpdatesResp, error) {
	var out GetUpdatesResp
	err := c.postJSON(ctx, "getupdates", map[string]any{
		"get_updates_buf": cursor,
	}, 38*time.Second, &out)
	if err != nil {
		if isTimeoutError(err) && ctx.Err() == nil {
			return &GetUpdatesResp{GetUpdatesBuf: cursor}, nil
		}
		return nil, err
	}
	return &out, nil
}

func (c *Client) SendMessage(ctx context.Context, toUserID, clientID, contextToken string, item MessageItem) (*SendMessageResp, error) {
	var out SendMessageResp
	err := c.postJSON(ctx, "sendmessage", map[string]any{
		"msg": OutboundMsg{
			FromUserID:   "",
			ToUserID:     toUserID,
			ClientID:     clientID,
			MessageType:  2,
			MessageState: 2,
			ContextToken: contextToken,
			ItemList:     []MessageItem{item},
		},
	}, 30*time.Second, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetConfig(ctx context.Context, userID, contextToken string) (*GetConfigResp, error) {
	var out GetConfigResp
	payload := map[string]any{
		"ilink_user_id": userID,
	}
	if contextToken != "" {
		payload["context_token"] = contextToken
	}
	if err := c.postJSON(ctx, "getconfig", payload, 10*time.Second, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) SendTyping(ctx context.Context, userID, typingTicket string, cancel bool) error {
	status := 1
	if cancel {
		status = 2
	}
	return c.postJSON(ctx, "sendtyping", map[string]any{
		"ilink_user_id": userID,
		"typing_ticket": typingTicket,
		"status":        status,
	}, 10*time.Second, nil)
}

func (c *Client) UploadMedia(ctx context.Context, toUserID string, rawData []byte, fileName string, isImage bool) (MessageItem, error) {
	aesKey := make([]byte, 16)
	if _, err := rand.Read(aesKey); err != nil {
		return MessageItem{}, err
	}
	fileKeyBytes := make([]byte, 16)
	if _, err := rand.Read(fileKeyBytes); err != nil {
		return MessageItem{}, err
	}
	fileKey := hex.EncodeToString(fileKeyBytes)
	hexKey, b64HexKey, err := crypto.EncodeOutboundAESKey(aesKey)
	if err != nil {
		return MessageItem{}, err
	}

	ciphertext, err := crypto.EncryptAES128ECB(rawData, aesKey)
	if err != nil {
		return MessageItem{}, err
	}
	sum := md5.Sum(rawData)
	mediaType := 3
	if isImage {
		mediaType = 1
	}

	var upResp getUploadURLResp
	if err := c.postJSON(ctx, "getuploadurl", map[string]any{
		"filekey":       fileKey,
		"media_type":    mediaType,
		"to_user_id":    toUserID,
		"rawsize":       len(rawData),
		"rawfilemd5":    hex.EncodeToString(sum[:]),
		"filesize":      len(ciphertext),
		"no_need_thumb": true,
		"aeskey":        hexKey,
	}, 20*time.Second, &upResp); err != nil {
		return MessageItem{}, err
	}

	uploadURL := strings.TrimSpace(upResp.UploadFullURL)
	if uploadURL == "" && upResp.UploadParam != "" {
		q := url.Values{}
		q.Set("encrypted_query_param", upResp.UploadParam)
		q.Set("filekey", fileKey)
		uploadURL = DefaultCDNBaseURL + "/c2c/upload?" + q.Encode()
	}
	if !config.IsTrustedWeixinURL(uploadURL) {
		return MessageItem{}, fmt.Errorf("untrusted CDN upload URL returned by server")
	}

	reqCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	resp, err := c.doCDN(reqCtx, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(reqCtx, http.MethodPost, uploadURL, bytes.NewReader(ciphertext))
		if rErr == nil {
			r.Header.Set("Content-Type", "application/octet-stream")
		}
		return r, rErr
	})
	if err != nil {
		return MessageItem{}, fmt.Errorf("cdn upload failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MessageItem{}, fmt.Errorf("cdn upload HTTP %d", resp.StatusCode)
	}
	dlParam := strings.TrimSpace(resp.Header.Get("x-encrypted-param"))
	if dlParam == "" {
		return MessageItem{}, errors.New("cdn upload missing x-encrypted-param response header")
	}

	media := &MediaRef{
		EncryptQueryParam: dlParam,
		AESKey:            b64HexKey,
		EncryptType:       1,
	}
	if isImage {
		return MessageItem{
			Type: 2,
			ImageItem: &ImageItem{
				Media:   media,
				MidSize: len(ciphertext),
			},
		}, nil
	}
	safeName := filepath.Base(strings.TrimSpace(fileName))
	if safeName == "" || safeName == "." || safeName == "/" {
		safeName = "attachment.bin"
	}
	return MessageItem{
		Type: 4,
		FileItem: &FileItem{
			Media:    media,
			FileName: safeName,
			Len:      strconv.Itoa(len(rawData)),
		},
	}, nil
}

func (c *Client) DownloadMedia(ctx context.Context, media *MediaRef, hexKey string, allowUnencrypted bool, maxBytes int64) ([]byte, error) {
	if media == nil {
		return nil, errors.New("missing media reference")
	}
	if maxBytes <= 0 {
		maxBytes = config.DefaultMaxFileBytes
	}
	dlURL := strings.TrimSpace(media.FullURL)
	if dlURL == "" && media.EncryptQueryParam != "" {
		q := url.Values{}
		q.Set("encrypted_query_param", media.EncryptQueryParam)
		dlURL = DefaultCDNBaseURL + "/c2c/download?" + q.Encode()
	}
	if !config.IsTrustedWeixinURL(dlURL) {
		return nil, errors.New("untrusted CDN download URL")
	}

	reqCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := c.doCDN(reqCtx, func() (*http.Request, error) {
		return http.NewRequestWithContext(reqCtx, http.MethodGet, dlURL, nil)
	})
	if err != nil {
		return nil, fmt.Errorf("cdn download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cdn download HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+33))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes+16 {
		return nil, fmt.Errorf("attachment exceeds max_file_bytes (%d)", maxBytes)
	}

	key, err := crypto.DecodeWeixinAESKey(hexKey, media.AESKey)
	if err != nil {
		return nil, err
	}
	if len(key) > 0 {
		plain, err := crypto.DecryptAES128ECB(data, key)
		if err != nil {
			return nil, err
		}
		data = plain
	} else if !allowUnencrypted {
		return nil, errors.New("missing media decryption key")
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("attachment exceeds max_file_bytes (%d)", maxBytes)
	}
	return data, nil
}

func (c *Client) doCDN(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < cdnMaxRetries; attempt++ {
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err == nil && resp.StatusCode < 500 {
			return resp, nil
		}
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		if ctx.Err() != nil || attempt == cdnMaxRetries-1 {
			break
		}
		c.httpClient.CloseIdleConnections()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, lastErr
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
