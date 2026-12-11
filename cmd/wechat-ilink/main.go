package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/pku-zhb/wechat-ilink-cli/internal/config"
	"github.com/pku-zhb/wechat-ilink-cli/internal/ilink"
	"github.com/pku-zhb/wechat-ilink-cli/internal/qr"
	"github.com/pku-zhb/wechat-ilink-cli/internal/service"
	"github.com/pku-zhb/wechat-ilink-cli/internal/store"
)

const Version = "0.1.0"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage(os.Stdout)
		return 0
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "-h", "--help", "help":
		printUsage(os.Stdout)
		return 0
	case "-v", "--version", "version":
		fmt.Printf("wechat-ilink %s\n", Version)
		return 0
	case "login":
		return cmdLogin(rest)
	case "daemon":
		return cmdDaemon(rest)
	case "read":
		return cmdRead(rest)
	case "send":
		return cmdSend(rest)
	case "send-file":
		return cmdSendFile(rest)
	case "typing":
		return cmdTyping(rest)
	case "status":
		return cmdStatus(rest)
	default:
		fmt.Fprintf(os.Stderr, "Error: unknown command %q\n\n", cmd)
		printUsage(os.Stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `wechat-ilink — Personal WeChat iLink CLI & daemon for AI agents

Usage:
  wechat-ilink <command> [flags]

Commands:
  login       Scan a terminal QR code with WeChat to bind and create config.toml
  daemon      Run long-polling receiver, media decryptor, quota queue, and wake hook
  read        Read inbound WeChat messages (text, voice transcripts, quotes, files)
  send        Send a text message to WeChat (reads stdin if no message argument given)
  send-file   Encrypt and send an image or file attachment to WeChat
  typing      Show or cancel the "Typing..." indicator in WeChat
  status      Show connection state, unread/queued counts, and proactive quota
  version     Print version

Global config resolution:
  --config <path> or $%s (default: ~/.config/wechat-ilink/config.toml)
`, config.EnvConfigPath)
}

func cmdLogin(args []string) int {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Path to config.toml to create or update")
	stateDir := fs.String("state-dir", config.DefaultStateDir(), "Directory for SQLite state, media, and bot.token")
	baseURL := fs.String("base-url", config.DefaultBaseURL, "WeChat iLink API base URL")
	botType := fs.String("bot-type", ilink.DefaultBotType, "iLink bot_type for QR login")
	timeout := fs.Duration("timeout", 5*time.Minute, "Maximum time to wait for QR confirmation")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	loginCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	cli, err := ilink.NewClient(*baseURL, "", "WeChatILinkCLI/"+Version)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}

	qrResp, err := cli.GetBotQRCode(loginCtx, *botType)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error fetching QR code: %v\n", err)
		return 1
	}

	printQR := func(url string) {
		if art, qrErr := qr.RenderHalfBlock(url); qrErr == nil {
			fmt.Println(art)
		}
		fmt.Printf("QR URL: %s\n", url)
		fmt.Println("Scan the QR code above in WeChat and confirm login...")
	}
	printQR(qrResp.QRCodeImgContent)

	pollBase := *baseURL
	activeQR := qrResp.QRCode
	scannedPrinted := false
	refreshCount := 0

	for loginCtx.Err() == nil {
		st, err := cli.GetQRCodeStatus(loginCtx, pollBase, activeQR)
		if err != nil {
			if loginCtx.Err() != nil {
				break
			}
			fmt.Fprintf(os.Stderr, "Error polling QR status: %v\n", err)
			return 1
		}

		switch st.Status {
		case "wait", "":
			// keep polling
		case "scaned":
			if !scannedPrinted {
				fmt.Println("QR code scanned — please tap Confirm on your phone...")
				scannedPrinted = true
			}
		case "scaned_but_redirect":
			if st.RedirectHost != "" {
				candidate := "https://" + strings.TrimPrefix(strings.TrimPrefix(st.RedirectHost, "https://"), "http://")
				if config.IsTrustedWeixinURL(candidate) {
					pollBase = candidate
				}
			}
		case "expired":
			refreshCount++
			if refreshCount > 3 {
				fmt.Fprintln(os.Stderr, "Error: QR code expired 3 times; aborting.")
				return 1
			}
			fmt.Println("QR code expired; refreshing...")
			nextQR, qErr := cli.GetBotQRCode(loginCtx, *botType)
			if qErr != nil {
				fmt.Fprintf(os.Stderr, "Error refreshing QR code: %v\n", qErr)
				return 1
			}
			activeQR = nextQR.QRCode
			scannedPrinted = false
			printQR(nextQR.QRCodeImgContent)
		case "confirmed":
			if st.ILinkBotID == "" || st.BotToken == "" || st.ILinkUserID == "" {
				fmt.Fprintln(os.Stderr, "Error: login confirmed but response missed bot_id, user_id, or bot_token.")
				return 1
			}
			finalBase := *baseURL
			if st.BaseURL != "" && config.IsTrustedWeixinURL(st.BaseURL) {
				finalBase = st.BaseURL
			}
			tokPath, saveErr := config.SaveLogin(*cfgPath, *stateDir, finalBase, st.ILinkBotID, st.ILinkUserID, st.BotToken)
			if saveErr != nil {
				fmt.Fprintf(os.Stderr, "Error saving config: %v\n", saveErr)
				return 1
			}
			fmt.Printf("Login confirmed!\n  Bot ID:     %s\n  Owner ID:   %s\n  Config:     %s\n  Token file: %s (mode 0600)\n",
				st.ILinkBotID, st.ILinkUserID, config.ExpandHome(*cfgPath), tokPath)
			return 0
		default:
			fmt.Fprintf(os.Stderr, "Login ended with status: %s\n", st.Status)
			return 1
		}
		select {
		case <-loginCtx.Done():
		case <-time.After(1 * time.Second):
		}
	}
	fmt.Fprintln(os.Stderr, "Login timed out or interrupted.")
	return 1
}

func cmdDaemon(args []string) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Path to config.toml")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	svc, err := service.New(ctx, *cfgPath, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer svc.Close()

	if err := svc.RunDaemon(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Daemon exited with error: %v\n", err)
		return 1
	}
	return 0
}

func cmdRead(args []string) int {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Path to config.toml")
	unread := fs.Bool("unread", true, "Read only unread messages (set --unread=false for recent history)")
	allRecent := fs.Bool("recent", false, "Read recent message history instead of unread only")
	noAck := fs.Bool("no-ack", false, "Do not mark returned unread messages as read")
	limit := fs.Int("limit", 50, "Maximum number of messages to return")
	asJSON := fs.Bool("json", false, "Output JSON array")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx := context.Background()
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer st.Close()

	if st.HasPendingAttachments() {
		if cli, cErr := ilink.NewClient(cfg.BaseURL, "", "WeChatILinkCLI/"+Version); cErr == nil {
			svc := &service.Service{Cfg: cfg, Store: st, Client: cli}
			svc.RetryPendingAttachments(ctx)
		}
	}

	unreadOnly := *unread && !*allRecent
	msgs, err := st.ReadInbox(ctx, unreadOnly, *limit, !*noAck)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading inbox: %v\n", err)
		return 1
	}

	if *asJSON {
		if msgs == nil {
			msgs = []store.InboxMessage{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(msgs)
		return 0
	}

	if len(msgs) == 0 {
		if unreadOnly {
			fmt.Println("No unread WeChat messages.")
		} else {
			fmt.Println("No WeChat messages in local history.")
		}
		return 0
	}

	for _, m := range msgs {
		ts := time.UnixMilli(m.CreatedMs).UTC().Format("2006-01-02 15:04:05Z")
		fmt.Printf("[seq=%d id=%s time=%s kind=%s]\n", m.Seq, m.ID[:8], ts, m.Kind)
		if m.Quote != "" {
			fmt.Printf("  > %s\n", m.Quote)
		}
		if m.Text != "" {
			for _, line := range strings.Split(m.Text, "\n") {
				fmt.Printf("  %s\n", line)
			}
		}
		for _, att := range m.Attachments {
			if att.Error != "" {
				fmt.Printf("  [attachment error: kind=%s name=%s err=%s]\n", att.Kind, att.FileName, att.Error)
			} else {
				fmt.Printf("  [attachment: kind=%s name=%s size=%d path=%s]\n", att.Kind, att.FileName, att.SizeBytes, att.LocalPath)
			}
		}
	}
	return 0
}

func cmdSend(args []string) int {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Path to config.toml")
	useStdin := fs.Bool("stdin", false, "Read message body from stdin")
	asJSON := fs.Bool("json", false, "Emit JSON send receipt")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var body string
	if !*useStdin && fs.NArg() > 0 {
		body = strings.Join(fs.Args(), " ")
	} else {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading stdin: %v\n", err)
			return 1
		}
		body = string(raw)
	}
	if strings.TrimSpace(body) == "" {
		fmt.Fprintln(os.Stderr, "Error: message body is empty (pass text argument or pipe via stdin).")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	svc, err := service.New(ctx, *cfgPath, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer svc.Close()

	res, err := svc.SendText(ctx, body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error sending message: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}
	if res.HeldByQuota > 0 && res.Delivered == 0 {
		fmt.Printf("Queued %d chunk(s) locally (proactive WeChat quota reached; will auto-deliver on next user reply).\n", res.Enqueued)
	} else {
		fmt.Printf("Sent %d/%d chunk(s) to WeChat (queued_by_quota=%d).\n", res.Delivered, res.Enqueued, res.HeldByQuota)
	}
	return 0
}

func cmdSendFile(args []string) int {
	fs := flag.NewFlagSet("send-file", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Path to config.toml")
	forceImage := fs.Bool("image", false, "Force sending as WeChat image item instead of file attachment")
	caption := fs.String("caption", "", "Optional text caption sent immediately after the file")
	asJSON := fs.Bool("json", false, "Emit JSON send receipt")
	// Allow flags either before or after the file path.
	var fileArg string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if (a == "--config" || a == "-config" || a == "--caption" || a == "-caption") && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else if fileArg == "" {
			fileArg = a
		} else {
			flagArgs = append(flagArgs, a)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}
	if fileArg == "" && fs.NArg() > 0 {
		fileArg = fs.Arg(0)
	}
	if strings.TrimSpace(fileArg) == "" {
		fmt.Fprintln(os.Stderr, "Usage: wechat-ilink send-file <path> [--image] [--caption \"...\"]")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc, err := service.New(ctx, *cfgPath, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer svc.Close()

	res, err := svc.SendFile(ctx, fileArg, *forceImage, *caption)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error sending file: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}
	fmt.Printf("Sent file %s to WeChat (delivered=%d/%d, queued_by_quota=%d).\n", fileArg, res.Delivered, res.Enqueued, res.HeldByQuota)
	return 0
}

func cmdTyping(args []string) int {
	fs := flag.NewFlagSet("typing", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Path to config.toml")
	cancelFlag := fs.Bool("cancel", false, "Cancel the typing indicator")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	svc, err := service.New(ctx, *cfgPath, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer svc.Close()

	if err := svc.SendTyping(ctx, *cancelFlag); err != nil {
		if errors.Is(err, service.ErrNoContextToken) {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "Error sending typing indicator: %v\n", err)
		return 1
	}
	if *cancelFlag {
		fmt.Println("Typing indicator cancelled.")
	} else {
		fmt.Println("Typing indicator sent.")
	}
	return 0
}

func cmdStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultConfigPath(), "Path to config.toml")
	asJSON := fs.Bool("json", false, "Emit JSON status")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer st.Close()

	sum, err := st.Status()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}

	if *asJSON {
		payload := map[string]any{
			"bot_id":    cfg.BotID,
			"owner_id":  cfg.OwnerID,
			"base_url":  cfg.BaseURL,
			"state_dir": cfg.StateDir,
			"status":    sum,
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(payload)
		return 0
	}

	fmt.Printf("Bot ID:             %s\n", cfg.BotID)
	fmt.Printf("Owner ID:           %s\n", cfg.OwnerID)
	fmt.Printf("State Dir:          %s\n", cfg.StateDir)
	fmt.Printf("Context Ready:      %v\n", sum.HasContextToken)
	fmt.Printf("Unread Inbox:       %d\n", sum.UnreadCount)
	fmt.Printf("Queued Outbox:      %d\n", sum.QueuedOutboxCount)
	fmt.Printf("Proactive Quota:    %d/%d used (holding=%v)\n", sum.PostsSinceInbound, sum.QuotaLimit, sum.QuotaHolding)
	if sum.LastPollMs > 0 {
		fmt.Printf("Last Poll:          %s\n", time.UnixMilli(sum.LastPollMs).UTC().Format(time.RFC3339))
	}
	if sum.LastInboundMs > 0 {
		fmt.Printf("Last Inbound:       %s\n", time.UnixMilli(sum.LastInboundMs).UTC().Format(time.RFC3339))
	}
	if sum.LastDeliveryMs > 0 {
		fmt.Printf("Last Delivery:      %s\n", time.UnixMilli(sum.LastDeliveryMs).UTC().Format(time.RFC3339))
	}
	if sum.LastError != "" {
		fmt.Printf("Last Error:         %s\n", sum.LastError)
	}
	return 0
}
