package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

const mail163URL = "https://mail.163.com"
const (
	envMailUsername          = "MAIL163_USERNAME"
	envMailPassword          = "MAIL163_PASSWORD"
	maxBigAttachmentCount    = 5
	maxBigAttachmentSize     = 500 * 1024 * 1024
	bigAttachmentWaitTimeout = 45 * time.Minute
)

type MailServiceConfig struct {
	Headless    bool
	BrowserBin  string
	UserDataDir string
	Logger      *log.Logger
}

type MailService struct {
	mu      sync.Mutex
	cfg     MailServiceConfig
	browser *rod.Browser
	page    *rod.Page
	started bool
}

type LoginStatus struct {
	LoggedIn bool   `json:"logged_in"`
	Message  string `json:"message"`
}

type SendMailInput struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Content string `json:"content"`
}

func NewMailService(cfg MailServiceConfig) (*MailService, error) {
	if cfg.UserDataDir == "" {
		return nil, errors.New("user data dir is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stdout, "[163mail-service] ", log.LstdFlags)
	}
	return &MailService{cfg: cfg}, nil
}

func (s *MailService) Login(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.logStep("login", "ensuring browser session with fixed profile")
	page, err := s.openFreshPageLocked()
	if err != nil {
		return "", err
	}

	s.logStep("login", "opening 163 mail login page")
	if err := page.Navigate(mail163URL); err != nil {
		return "", fmt.Errorf("open login page: %w", err)
	}

	s.logStep("login", "checking env credentials for auto login")
	autoLoggedIn, message, err := s.tryAutoLoginLocked(ctx, page)
	if err != nil {
		return "", err
	}
	if autoLoggedIn {
		return message, nil
	}

	return "已打开固定浏览器会话并进入 https://mail.163.com。若未配置环境变量或自动登录失败，请在浏览器中手动完成登录，然后再调用 check_login_status。", nil
}

func (s *MailService) CheckLoginStatus(ctx context.Context) (*LoginStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.logStep("check_login_status", "checking current browser session")
	page, err := s.ensurePageLocked()
	if err != nil {
		s.logStep("check_login_status", "no current page, opening a fresh page")
		page, err = s.openFreshPageLocked()
		if err != nil {
			return nil, err
		}
	}

	if err := ensureMailPage(page); err != nil {
		return nil, err
	}

	return s.checkLoginStatusLocked(ctx, page)
}

func (s *MailService) SendMail(ctx context.Context, input SendMailInput) (string, error) {
	normalizedInput, err := normalizeAndValidateSendMailInput(input)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.logStep("send_mail", "preparing current browser session")
	page, err := s.openFreshPageLocked()
	if err != nil {
		return "", err
	}

	s.logStep("send_mail", "opening 163 mail page")
	if err := ensureMailPage(page); err != nil {
		return "", err
	}

	s.logStep("send_mail", "checking login status")
	status, err := s.checkLoginStatusLocked(ctx, page)
	if err != nil {
		return "", err
	}
	if !status.LoggedIn {
		s.logStep("send_mail", "current session is not logged in, trying auto login")
		autoLoggedIn, _, autoErr := s.tryAutoLoginLocked(ctx, page)
		if autoErr != nil {
			return "", autoErr
		}
		if !autoLoggedIn {
			return "", errors.New("未登录，请先调用 login。若已配置环境变量，会优先自动登录；否则请在浏览器中手动登录。")
		}

		s.logStep("send_mail", "re-checking login status after auto login")
		status, err = s.checkLoginStatusLocked(ctx, page)
		if err != nil {
			return "", err
		}
		if !status.LoggedIn {
			return "", errors.New("自动登录后仍未登录成功，请先调用 login 或在浏览器中手动登录。")
		}
	}

	s.logStep("send_mail", "waiting for compose button")
	composeSpan, err := s.waitElement(ctx, page, "li.js-component-component.ra0.mD0 span.oz0", 20*time.Second)
	if err != nil {
		return "", fmt.Errorf("wait compose button: %w", err)
	}
	s.logStep("send_mail", "clicking compose button")
	if err := composeSpan.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return "", fmt.Errorf("click compose button: %w", err)
	}

	s.logStep("send_mail", "waiting for recipient input")
	recipientInput, err := s.waitElement(ctx, page, `input.nui-editableAddr-ipt[aria-label*="收件人地址输入框"]`, 20*time.Second)
	if err != nil {
		return "", fmt.Errorf("wait recipient input: %w", err)
	}
	if err := recipientInput.SelectAllText(); err != nil {
		s.cfg.Logger.Printf("select recipient text: %v", err)
	}
	if err := recipientInput.Input(normalizedInput.To); err != nil {
		return "", fmt.Errorf("fill recipients: %w", err)
	}
	s.logStep("send_mail", "recipient filled")

	s.logStep("send_mail", "waiting for subject input")
	subjectInput, err := s.waitElement(ctx, page, `input[id$="_subjectInput"], input.nui-ipt-input[maxlength="256"]`, 15*time.Second)
	if err != nil {
		return "", fmt.Errorf("wait subject input: %w", err)
	}
	if err := subjectInput.SelectAllText(); err != nil {
		s.cfg.Logger.Printf("select subject text: %v", err)
	}
	if err := subjectInput.Input(normalizedInput.Subject); err != nil {
		return "", fmt.Errorf("fill subject: %w", err)
	}
	s.logStep("send_mail", "subject filled")

	s.logStep("send_mail", "filling mail content")
	if err := s.fillEditorContentLocked(ctx, page, normalizedInput.Content); err != nil {
		return "", err
	}
	s.logStep("send_mail", "mail content filled")

	s.logStep("send_mail", "clicking send button")
	if err := s.clickSendButtonLocked(ctx, page, "send_mail"); err != nil {
		return "", err
	}

	s.logStep("send_mail", "waiting for success confirmation")
	if _, err := s.waitElement(ctx, page, "svg#sucAnimIcon.suc-anim-icon.had-finish-anim", 20*time.Second); err != nil {
		return "", fmt.Errorf("wait success confirmation: %w", err)
	}

	return fmt.Sprintf("邮件发送成功，收件人: %s，主题: %s", normalizedInput.To, normalizedInput.Subject), nil
}

func (s *MailService) SendMailWithBigAttachment(ctx context.Context, input SendMailWithBigAttachmentInput) (string, error) {
	normalizedMailInput, normalizedAttachments, err := normalizeAndValidateSendMailWithBigAttachmentInput(input)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.logStep("send_mail_with_big_attachment", "preparing current browser session")
	page, err := s.openFreshPageLocked()
	if err != nil {
		return "", err
	}

	s.logStep("send_mail_with_big_attachment", "opening 163 mail page")
	if err := ensureMailPage(page); err != nil {
		return "", err
	}

	s.logStep("send_mail_with_big_attachment", "checking login status")
	status, err := s.checkLoginStatusLocked(ctx, page)
	if err != nil {
		return "", err
	}
	if !status.LoggedIn {
		s.logStep("send_mail_with_big_attachment", "current session is not logged in, trying auto login")
		autoLoggedIn, _, autoErr := s.tryAutoLoginLocked(ctx, page)
		if autoErr != nil {
			return "", autoErr
		}
		if !autoLoggedIn {
			return "", errors.New("未登录，请先调用 login。若已配置环境变量，会优先自动登录；否则请在浏览器中手动登录。")
		}

		s.logStep("send_mail_with_big_attachment", "re-checking login status after auto login")
		status, err = s.checkLoginStatusLocked(ctx, page)
		if err != nil {
			return "", err
		}
		if !status.LoggedIn {
			return "", errors.New("自动登录后仍未登录成功，请先调用 login 或在浏览器中手动登录。")
		}
	}

	if err := s.composeMailLocked(ctx, page, normalizedMailInput, "send_mail_with_big_attachment"); err != nil {
		return "", err
	}

	s.logStep("send_mail_with_big_attachment", "uploading attachment files")
	if err := s.uploadBigAttachmentsLocked(ctx, page, normalizedAttachments); err != nil {
		return "", err
	}

	s.logStep("send_mail_with_big_attachment", "clicking send button")
	if err := s.clickSendButtonLocked(ctx, page, "send_mail_with_big_attachment"); err != nil {
		return "", err
	}

	s.logStep("send_mail_with_big_attachment", "waiting for success confirmation")
	if _, err := s.waitElement(ctx, page, "svg#sucAnimIcon.suc-anim-icon.had-finish-anim", 20*time.Second); err != nil {
		return "", fmt.Errorf("wait success confirmation: %w", err)
	}

	return fmt.Sprintf(
		"邮件发送成功，收件人: %s，主题: %s，附件数: %d",
		normalizedMailInput.To,
		normalizedMailInput.Subject,
		len(normalizedAttachments),
	), nil
}

func (s *MailService) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resetSessionLocked()
}

func (s *MailService) composeMailLocked(ctx context.Context, page *rod.Page, input SendMailInput, flow string) error {
	s.logStep(flow, "waiting for compose button")
	composeSpan, err := s.waitElement(ctx, page, "li.js-component-component.ra0.mD0 span.oz0", 20*time.Second)
	if err != nil {
		return fmt.Errorf("wait compose button: %w", err)
	}
	s.logStep(flow, "clicking compose button")
	if err := composeSpan.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("click compose button: %w", err)
	}

	s.logStep(flow, "waiting for recipient input")
	recipientInput, err := s.waitElement(ctx, page, `input.nui-editableAddr-ipt[aria-label*="收件人地址输入框"]`, 20*time.Second)
	if err != nil {
		return fmt.Errorf("wait recipient input: %w", err)
	}
	if err := recipientInput.SelectAllText(); err != nil {
		s.cfg.Logger.Printf("select recipient text: %v", err)
	}
	if err := recipientInput.Input(input.To); err != nil {
		return fmt.Errorf("fill recipients: %w", err)
	}
	s.logStep(flow, "recipient filled")

	s.logStep(flow, "waiting for subject input")
	subjectInput, err := s.waitElement(ctx, page, `input[id$="_subjectInput"], input.nui-ipt-input[maxlength="256"]`, 15*time.Second)
	if err != nil {
		return fmt.Errorf("wait subject input: %w", err)
	}
	if err := subjectInput.SelectAllText(); err != nil {
		s.cfg.Logger.Printf("select subject text: %v", err)
	}
	if err := subjectInput.Input(input.Subject); err != nil {
		return fmt.Errorf("fill subject: %w", err)
	}
	s.logStep(flow, "subject filled")

	s.logStep(flow, "filling mail content")
	if err := s.fillEditorContentLocked(ctx, page, input.Content); err != nil {
		return err
	}
	s.logStep(flow, "mail content filled")
	return nil
}

func (s *MailService) uploadBigAttachmentsLocked(ctx context.Context, page *rod.Page, attachmentPaths []string) error {
	fileInput, err := s.waitElement(ctx, page, `input.O0[type="file"][multiple]`, 20*time.Second)
	if err != nil {
		return fmt.Errorf("wait attachment input: %w", err)
	}

	if err := fileInput.SetFiles(attachmentPaths); err != nil {
		return fmt.Errorf("set attachment files: %w", err)
	}

	if err := s.waitForAttachmentUploadSuccessLocked(ctx, page, attachmentPaths); err != nil {
		return err
	}
	return nil
}

func (s *MailService) waitForAttachmentUploadSuccessLocked(ctx context.Context, page *rod.Page, attachmentPaths []string) error {
	fileNames := make([]string, 0, len(attachmentPaths))
	for _, path := range attachmentPaths {
		fileNames = append(fileNames, filepath.Base(path))
	}

	uploadCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		uploadCtx, cancel = context.WithTimeout(ctx, bigAttachmentWaitTimeout)
		defer cancel()
	}

	s.logStep("send_mail_with_big_attachment", "waiting for attachment upload completion")
	lastProgressLogAt := time.Time{}
	poll := 0
	for {
		poll++
		select {
		case <-uploadCtx.Done():
			return fmt.Errorf("wait attachment upload completion: %w", uploadCtx.Err())
		default:
		}

		s.logStep("send_mail_with_big_attachment", fmt.Sprintf("attachment upload poll #%d started", poll))

		pageStateStartedAt := time.Now()
		pageState, pageStateErr := collectAttachmentPageDebugState(page)
		if pageStateErr != nil {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("attachment upload poll #%d page-state warning after %s: %v", poll, time.Since(pageStateStartedAt).Truncate(time.Millisecond), pageStateErr),
			)
		} else {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("attachment upload poll #%d page-state after %s: %s", poll, time.Since(pageStateStartedAt).Truncate(time.Millisecond), pageState),
			)
		}

		inspectStartedAt := time.Now()
		uploadedCount, snapshot, err := inspectAttachmentUploadState(page, fileNames)
		if err != nil {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("attachment upload poll #%d inspect warning after %s: %v", poll, time.Since(inspectStartedAt).Truncate(time.Millisecond), err),
			)
		} else {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("attachment upload poll #%d inspect after %s: uploaded=%d/%d, state=%s", poll, time.Since(inspectStartedAt).Truncate(time.Millisecond), uploadedCount, len(fileNames), snapshot),
			)
		}

		if err == nil && uploadedCount == len(fileNames) {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("all %d attachment(s) uploaded, final_state=%s", uploadedCount, snapshot),
			)
			return nil
		}
		if err == nil && time.Since(lastProgressLogAt) >= 2*time.Second {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("attachment upload progress: uploaded=%d/%d, state=%s", uploadedCount, len(fileNames), snapshot),
			)
			lastProgressLogAt = time.Now()
		}
		if err != nil && time.Since(lastProgressLogAt) >= 2*time.Second {
			s.logStep("send_mail_with_big_attachment", fmt.Sprintf("inspect attachment upload state warning: %v", err))
			lastProgressLogAt = time.Now()
		}

		errorScanStartedAt := time.Now()
		msg, msgErr := detectAttachmentUploadError(page)
		if msgErr != nil {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("attachment upload poll #%d error-scan warning after %s: %v", poll, time.Since(errorScanStartedAt).Truncate(time.Millisecond), msgErr),
			)
		} else {
			s.logStep(
				"send_mail_with_big_attachment",
				fmt.Sprintf("attachment upload poll #%d error-scan after %s: %s", poll, time.Since(errorScanStartedAt).Truncate(time.Millisecond), displayValue(strings.TrimSpace(msg), "<empty>")),
			)
		}
		if msgErr == nil && strings.TrimSpace(msg) != "" {
			return errors.New(msg)
		}

		s.logStep("send_mail_with_big_attachment", fmt.Sprintf("attachment upload poll #%d sleeping for 1500ms", poll))
		time.Sleep(1500 * time.Millisecond)
	}
}

func (s *MailService) clickSendButtonLocked(ctx context.Context, page *rod.Page, flow string) error {
	sendButton, err := s.findSendButton(ctx, page, 15*time.Second)
	if err != nil {
		return fmt.Errorf("find send button: %w", err)
	}

	if err := sendButton.ScrollIntoView(); err != nil {
		s.logStep(flow, fmt.Sprintf("scroll send button warning: %v", err))
	}

	if err := sendButton.Click(proto.InputMouseButtonLeft, 1); err == nil {
		s.logStep(flow, "send button clicked via rod click")
		return nil
	}

	s.logStep(flow, "rod click on send button failed, trying js click")
	if err := clickElementByJS(sendButton); err != nil {
		return fmt.Errorf("click send button: %w", err)
	}

	s.logStep(flow, "send button clicked via js click")
	return nil
}

func (s *MailService) findSendButton(ctx context.Context, page *rod.Page, timeout time.Duration) (*rod.Element, error) {
	selectors := []string{
		`div[role="button"]`,
		`div.js-component-button`,
		`span.nui-btn-text`,
		`button`,
		`a`,
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		for _, selector := range selectors {
			elements, err := page.Elements(selector)
			if err != nil {
				continue
			}

			for _, el := range elements {
				text, textErr := el.Text()
				if textErr != nil {
					continue
				}
				if strings.TrimSpace(text) != "发送" {
					continue
				}

				clickable, findErr := nearestClickableSendButton(el)
				if findErr != nil || clickable == nil {
					continue
				}

				visible, visErr := clickable.Visible()
				if visErr == nil && visible {
					return clickable, nil
				}
			}
		}

		time.Sleep(300 * time.Millisecond)
	}

	return nil, errors.New(`element with text "发送" not found`)
}

func nearestClickableSendButton(el *rod.Element) (*rod.Element, error) {
	current := el
	for range 6 {
		if current == nil {
			return nil, nil
		}

		tagName, err := current.Eval(`() => (this.tagName || "").toLowerCase()`)
		if err != nil {
			return nil, err
		}
		role, err := current.Attribute("role")
		if err != nil {
			return nil, err
		}
		className, err := current.Attribute("class")
		if err != nil {
			return nil, err
		}

		tag := strings.TrimSpace(tagName.Value.Str())
		classes := ""
		if className != nil {
			classes = *className
		}

		if tag == "button" || tag == "a" || (role != nil && *role == "button") || strings.Contains(classes, "js-component-button") {
			return current, nil
		}

		parent, parentErr := current.Parent()
		if parentErr != nil {
			return nil, parentErr
		}
		current = parent
	}

	return el, nil
}

func clickElementByJS(el *rod.Element) error {
	_, err := el.Eval(`() => {
		const fireMouseSequence = (node) => {
			for (const type of ["mouseover", "mousedown", "mouseup", "click"]) {
				node.dispatchEvent(new MouseEvent(type, {
					bubbles: true,
					cancelable: true,
					view: window
				}));
			}
		};

		fireMouseSequence(this);
		this.click();
		return true;
	}`)
	return err
}

func (s *MailService) ensurePageLocked() (*rod.Page, error) {
	if s.browser == nil || s.page == nil || !s.started {
		return nil, errors.New("no active browser session")
	}
	return s.page, nil
}

func (s *MailService) ensureBrowserStartedLocked() error {
	if s.started && s.browser != nil {
		return nil
	}

	if err := os.MkdirAll(filepath.Clean(s.cfg.UserDataDir), 0o755); err != nil {
		return fmt.Errorf("create user data dir root: %w", err)
	}

	l := launcher.New().
		Headless(s.cfg.Headless).
		UserDataDir(s.cfg.UserDataDir).
		Leakless(false)

	if s.cfg.BrowserBin != "" {
		l = l.Bin(s.cfg.BrowserBin)
	}

	s.logStep("session", "using browser binary "+displayValue(s.cfg.BrowserBin, "<rod default browser>"))
	s.logStep("session", "using profile dir "+s.cfg.UserDataDir)

	controlURL, err := l.Launch()
	if err != nil {
		return fmt.Errorf("launch browser: %w", err)
	}

	browser := rod.New().ControlURL(controlURL)
	if err := browser.Connect(); err != nil {
		return fmt.Errorf("connect browser: %w", err)
	}

	s.browser = browser
	s.started = true
	s.logStep("session", "started browser session with fixed profile "+s.cfg.UserDataDir)
	return nil
}

func (s *MailService) openFreshPageLocked() (*rod.Page, error) {
	if err := s.ensureBrowserStartedLocked(); err != nil {
		return nil, err
	}

	if s.page != nil {
		_ = s.page.Close()
		s.page = nil
	}

	page, err := s.browser.Page(proto.TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		return nil, fmt.Errorf("create page: %w", err)
	}
	s.page = page
	return page, nil
}

func (s *MailService) resetSessionLocked() error {
	var closeErr error
	if s.browser != nil {
		closeErr = s.browser.Close()
	}

	s.browser = nil
	s.page = nil
	s.started = false

	if closeErr != nil {
		return fmt.Errorf("close browser: %w", closeErr)
	}
	return nil
}

func (s *MailService) checkLoginStatusLocked(ctx context.Context, page *rod.Page) (*LoginStatus, error) {
	s.logStep("check_login_status", "waiting for login marker #dvNavContainer")
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(1200 * time.Millisecond):
	}

	hasLoginMarker, _, err := page.Has("#dvNavContainer")
	if err != nil {
		return nil, fmt.Errorf("check login status: %w", err)
	}
	if hasLoginMarker {
		return &LoginStatus{
			LoggedIn: true,
			Message:  "检测到 #dvNavContainer，当前已登录 163 邮箱。",
		}, nil
	}

	return &LoginStatus{
		LoggedIn: false,
		Message:  "未检测到 #dvNavContainer，请先在浏览器中手动登录 163 邮箱。",
	}, nil
}

func (s *MailService) fillEditorContentLocked(ctx context.Context, page *rod.Page, content string) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		ok, err := s.fillAppEditorIframe(ctx, page, content)
		if err == nil && ok {
			s.logStep("send_mail", "content written via APP-editor iframe")
			return nil
		}

		ok, err = setEditorContentByJS(page, content)
		if err == nil && ok {
			s.logStep("send_mail", "content written via generic iframe JS")
			return nil
		}

		iframes, err := page.Elements("iframe")
		if err == nil {
			for _, iframe := range iframes {
				framePage, err := iframe.Frame()
				if err != nil || framePage == nil {
					continue
				}

				body, err := framePage.Element(`body.nui-scroll[contenteditable="true"]`)
				if err != nil || body == nil {
					continue
				}

				if err := body.Focus(); err != nil {
					return fmt.Errorf("focus mail content: %w", err)
				}
				if err := body.SelectAllText(); err != nil {
					s.cfg.Logger.Printf("select body text: %v", err)
				}
				if err := body.Input(content); err != nil {
					return fmt.Errorf("fill mail content: %w", err)
				}
				s.logStep("send_mail", "content written via fallback iframe input")
				return nil
			}
		}

		time.Sleep(300 * time.Millisecond)
	}

	return errors.New("未找到邮件正文输入框 iframe")
}

func (s *MailService) fillAppEditorIframe(ctx context.Context, page *rod.Page, content string) (bool, error) {
	iframe, err := page.Element("iframe.APP-editor-iframe")
	if err != nil || iframe == nil {
		return false, err
	}

	framePage, err := iframe.Frame()
	if err != nil || framePage == nil {
		return false, err
	}

	body, err := framePage.Element(`body.nui-scroll[contenteditable="true"]`)
	if err != nil || body == nil {
		return false, err
	}

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	default:
	}

	if err := body.Focus(); err != nil {
		return false, fmt.Errorf("focus mail content: %w", err)
	}

	result, err := body.Eval(`(el, content) => {
		const escapeHTML = (value) =>
			value
				.replace(/&/g, "&amp;")
				.replace(/</g, "&lt;")
				.replace(/>/g, "&gt;")
				.replace(/"/g, "&quot;")
				.replace(/'/g, "&#39;");

		const html = escapeHTML(content).replace(/\n/g, "<br>");
		el.innerHTML = '<div style="margin:0;">' + html + '</div>';
		el.dispatchEvent(new Event("input", { bubbles: true }));
		el.dispatchEvent(new Event("change", { bubbles: true }));
		return el.innerText.includes(content.split("\n")[0] || "");
	}`, content)
	if err != nil {
		return false, fmt.Errorf("set mail content: %w", err)
	}

	return result.Value.Bool(), nil
}

func setEditorContentByJS(page *rod.Page, content string) (bool, error) {
	result, err := page.Eval(`(content) => {
		const escapeHTML = (value) =>
			value
				.replace(/&/g, "&amp;")
				.replace(/</g, "&lt;")
				.replace(/>/g, "&gt;")
				.replace(/"/g, "&quot;")
				.replace(/'/g, "&#39;");

		for (const iframe of document.querySelectorAll("iframe")) {
			const body = iframe.contentDocument && iframe.contentDocument.body;
			if (!body) continue;
			if (body.getAttribute("contenteditable") !== "true") continue;

			const html = escapeHTML(content).replace(/\n/g, "<br>");
			body.focus();
			body.innerHTML = '<div style="margin:0;">' + html + '</div>';
			body.dispatchEvent(new Event("input", { bubbles: true }));
			body.dispatchEvent(new Event("change", { bubbles: true }));
			return true;
		}
		return false;
	}`, content)
	if err != nil {
		return false, err
	}

	return result.Value.Bool(), nil
}

func (s *MailService) waitElement(ctx context.Context, page *rod.Page, selector string, timeout time.Duration) (*rod.Element, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		el, err := page.Element(selector)
		if err == nil && el != nil {
			if visible, visErr := el.Visible(); visErr == nil && visible {
				return el, nil
			}
		}

		time.Sleep(300 * time.Millisecond)
	}
	return nil, fmt.Errorf("element not found or not visible: %s", selector)
}

func (s *MailService) findSpanByText(ctx context.Context, page *rod.Page, selector string, targetText string, timeout time.Duration) (*rod.Element, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		elements, err := page.Elements(selector)
		if err == nil {
			for _, el := range elements {
				text, textErr := el.Text()
				if textErr != nil {
					continue
				}
				if strings.TrimSpace(text) == targetText {
					visible, visErr := el.Visible()
					if visErr == nil && visible {
						return el, nil
					}
				}
			}
		}

		time.Sleep(300 * time.Millisecond)
	}
	return nil, fmt.Errorf("element with text %q not found", targetText)
}

func ensureMailPage(page *rod.Page) error {
	info, err := page.Info()
	if err != nil {
		return fmt.Errorf("read page info: %w", err)
	}
	if info.URL == "" || info.URL == "about:blank" {
		if err := page.Navigate(mail163URL); err != nil {
			return fmt.Errorf("open login page: %w", err)
		}
	}
	return nil
}

func (s *MailService) tryAutoLoginLocked(ctx context.Context, page *rod.Page) (bool, string, error) {
	username := normalizeLoginUsername(os.Getenv(envMailUsername))
	password := strings.TrimSpace(os.Getenv(envMailPassword))
	if username == "" || password == "" {
		s.logStep("login", "env credentials not configured, fallback to manual login")
		return false, "", nil
	}

	s.logStep("login", "env credentials found, trying auto login")
	select {
	case <-ctx.Done():
		return false, "", ctx.Err()
	case <-time.After(2 * time.Second):
	}

	if ok, _ := s.tryAutoLoginInFrames(ctx, page, username, password); ok {
		status, err := s.waitForLoginSuccessLocked(ctx, page, 20*time.Second)
		if err != nil {
			return false, "", err
		}
		if status.LoggedIn {
			return true, "已使用环境变量自动登录 163 邮箱。", nil
		}
		if loginErrMsg, msgErr := s.detectLoginErrorMessage(ctx, page); msgErr == nil && strings.TrimSpace(loginErrMsg) != "" {
			s.logStep("login", "login page error message: "+loginErrMsg)
		}
	}

	s.logStep("login", "auto login did not complete, fallback to manual login")
	return false, "", nil
}

func (s *MailService) tryAutoLoginInFrames(ctx context.Context, page *rod.Page, username string, password string) (bool, error) {
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		default:
		}

		s.logStep("login", fmt.Sprintf("auto login attempt %d on top page", attempt))
		if ok, err := s.tryAutoLoginOnPage(page, username, password); err == nil && ok {
			return true, nil
		} else if err != nil {
			s.logStep("login", fmt.Sprintf("top page auto login error: %v", err))
		}

		iframes, err := page.Elements("iframe")
		if err == nil {
			s.logStep("login", fmt.Sprintf("scanning %d iframe(s) for login form", len(iframes)))
			for idx, iframe := range iframes {
				framePage, ferr := iframe.Frame()
				if ferr != nil || framePage == nil {
					if ferr != nil {
						s.logStep("login", fmt.Sprintf("iframe %d frame access error: %v", idx, ferr))
					}
					continue
				}
				s.logStep("login", fmt.Sprintf("auto login attempt %d in iframe %d", attempt, idx))
				if ok, err := s.tryAutoLoginOnPage(framePage, username, password); err == nil && ok {
					return true, nil
				} else if err != nil {
					s.logStep("login", fmt.Sprintf("iframe %d auto login error: %v", idx, err))
				}
			}
		} else {
			s.logStep("login", fmt.Sprintf("list iframe error: %v", err))
		}
		if attempt < maxAttempts {
			time.Sleep(500 * time.Millisecond)
		}
	}
	s.logStep("login", fmt.Sprintf("auto login form not found after %d attempts", maxAttempts))
	return false, nil
}

func (s *MailService) tryAutoLoginOnPage(page *rod.Page, username string, password string) (bool, error) {
	if switchToNormal, err := firstElement(page, "#lbNormal"); err == nil && switchToNormal != nil {
		if visible, visErr := switchToNormal.Visible(); visErr == nil && visible {
			s.logStep("login", "found QR login view, clicking #lbNormal to switch to account login")
			_ = switchToNormal.Click(proto.InputMouseButtonLeft, 1)
			time.Sleep(800 * time.Millisecond)
		}
	}

	userSelectors := []string{
		`input[name="email"]`,
		`input[data-loginname="loginEmail"]`,
		`input[placeholder*="邮箱"]`,
		`input[data-type="email"]`,
	}
	passSelectors := []string{
		`input[name="password"]`,
		`input[data-loginname="loginPassword"]`,
		`input.dlpwd[type="password"]`,
		`input[placeholder*="密码"][type="password"]`,
		`input[type="password"]:not([style*="display:none"])`,
	}
	passAreaSelectors := []string{
		`input#pwdtext`,
		`div.u-input.box`,
		`input[name="password"]`,
	}
	loginSelectors := []string{
		`div.j-power-btn.loginbox a#dologin`,
		`a#dologin`,
		`a[data-action="dologin"]`,
		`button[type="submit"]`,
		`input[type="submit"]`,
	}

	userInput, err := firstElement(page, userSelectors...)
	if err != nil || userInput == nil {
		if err != nil {
			s.logStep("login", fmt.Sprintf("find username input error: %v", err))
		} else {
			s.logStep("login", "username input not found on current page")
		}
		return false, err
	}
	s.logStep("login", "username input found")

	passInput, err := firstElement(page, passSelectors...)
	if err != nil || passInput == nil {
		if err != nil {
			s.logStep("login", fmt.Sprintf("find password input error: %v", err))
		} else {
			s.logStep("login", "password input not found on current page")
		}
		return false, err
	}
	s.logStep("login", "password input found")

	loginButton, err := firstElement(page, loginSelectors...)
	if err != nil {
		s.logStep("login", fmt.Sprintf("find login button error: %v", err))
		return false, err
	}
	if loginButton == nil {
		s.logStep("login", "login button not found on current page")
	} else {
		s.logStep("login", "login button found")
	}

	if err := setInputValueOnPage(page, userSelectors, username); err != nil {
		s.logStep("login", fmt.Sprintf("fill username error: %v", err))
		return false, err
	}
	if ok, actualLen, verifyErr := verifyInputValueLengthOnPage(page, userSelectors, len(username)); verifyErr != nil {
		s.logStep("login", fmt.Sprintf("verify username error: %v", verifyErr))
	} else if !ok {
		s.logStep("login", fmt.Sprintf("username value length mismatch, expected=%d actual=%d", len(username), actualLen))
		return false, errors.New("username value not applied")
	}
	s.logStep("login", "username filled")

	// 163 login form may rerender after username input; re-check selectors.
	passInput, err = firstElement(page, passSelectors...)
	if err != nil || passInput == nil {
		if err != nil {
			s.logStep("login", fmt.Sprintf("re-find password input error: %v", err))
		} else {
			s.logStep("login", "password input disappeared after username fill")
		}
		return false, err
	}
	s.logStep("login", "password input re-acquired")

	loginButton, err = firstElement(page, loginSelectors...)
	if err != nil {
		s.logStep("login", fmt.Sprintf("re-find login button error: %v", err))
		return false, err
	}
	if loginButton != nil {
		s.logStep("login", "login button re-acquired")
	}

	if rememberLogin, err := firstElement(page, `input#un-login[name="un-login"]`); err == nil && rememberLogin != nil {
		s.logStep("login", "remember-login checkbox found")
		if checked, checkErr := rememberLogin.Property("checked"); checkErr == nil && !checked.Bool() {
			_ = rememberLogin.Click(proto.InputMouseButtonLeft, 1)
			time.Sleep(200 * time.Millisecond)
			s.logStep("login", "remember-login checkbox checked")
		}

		// Checkbox interaction may rerender the password field; reacquire it again.
		passInput, err = firstElement(page, passSelectors...)
		if err != nil || passInput == nil {
			if err != nil {
				s.logStep("login", fmt.Sprintf("re-find password input after remember-login error: %v", err))
			} else {
				s.logStep("login", "password input disappeared after remember-login")
			}
			return false, err
		}
		s.logStep("login", "password input re-acquired after remember-login")
	} else {
		s.logStep("login", "remember-login checkbox not found")
	}

	s.logStep("login", "filling password")
	if err := clickElementOnPage(page, passAreaSelectors); err == nil {
		s.logStep("login", "password area activated")
		time.Sleep(200 * time.Millisecond)
	} else {
		s.logStep("login", fmt.Sprintf("activate password area warning: %v", err))
	}

	if err := setPasswordValueOnPage(page, password); err != nil {
		s.logStep("login", fmt.Sprintf("fill password via composite page error: %v", err))
		return false, err
	}
	if ok, actualLen, verifyErr := verifyInputValueLengthOnPage(page, passSelectors, len(password)); verifyErr != nil {
		s.logStep("login", fmt.Sprintf("verify password after page error: %v", verifyErr))
		return false, verifyErr
	} else if !ok {
		s.logStep("login", fmt.Sprintf("password page fill not applied, expected=%d actual=%d", len(password), actualLen))
		return false, errors.New("password value not applied")
	}
	s.logStep("login", "password filled via page context")
	s.logStep("login", "password filled")

	time.Sleep(500 * time.Millisecond)
	s.logStep("login", "re-acquiring login button after password fill")
	loginButton, err = firstElement(page, loginSelectors...)
	if err != nil {
		s.logStep("login", fmt.Sprintf("re-find login button after password fill error: %v", err))
		return false, err
	}
	if loginButton != nil {
		s.logStep("login", "login button re-acquired after password fill")
	}

	if loginButton != nil {
		s.logStep("login", "clicking login button")
		if err := clickElementOnPage(page, loginSelectors); err == nil {
			s.logStep("login", "login button clicked")
			return true, nil
		} else {
			s.logStep("login", fmt.Sprintf("click login button error: %v", err))
		}
	}

	if buttons, err := page.Elements("button, a, span, div"); err == nil {
		for _, el := range buttons {
			text, textErr := el.Text()
			if textErr != nil {
				continue
			}
			trimmed := strings.TrimSpace(text)
			if trimmed == "登录" || trimmed == "登 录" {
				if err := el.Click(proto.InputMouseButtonLeft, 1); err == nil {
					s.logStep("login", "fallback login button clicked by text match")
					return true, nil
				} else {
					s.logStep("login", fmt.Sprintf("fallback click login button error: %v", err))
				}
			}
		}
	}

	s.logStep("login", "login controls found but submit action not triggered")
	return false, nil
}

func firstElement(page *rod.Page, selectors ...string) (*rod.Element, error) {
	for _, selector := range selectors {
		elements, err := page.Elements(selector)
		if err != nil {
			continue
		}
		for _, el := range elements {
			if el != nil {
				return el, nil
			}
		}
	}
	return nil, nil
}

func setInputValueOnPage(page *rod.Page, selectors []string, value string) error {
	_, err := page.Eval(`(selectors, value) => {
		const find = () => {
			for (const selector of selectors) {
				const node = document.querySelector(selector);
				if (node) return node;
			}
			return null;
		};
		const node = find();
		if (!node) {
			throw new Error("input not found");
		}
		const setter =
			Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")?.set ||
			Object.getOwnPropertyDescriptor(window.HTMLTextAreaElement.prototype, "value")?.set;
		if (setter) {
			setter.call(node, value);
		} else {
			node.value = value;
		}
		node.dispatchEvent(new InputEvent("input", { bubbles: true, data: value, inputType: "insertText" }));
		node.dispatchEvent(new Event("change", { bubbles: true }));
		node.dispatchEvent(new Event("blur", { bubbles: true }));
		return true;
	}`, selectors, value)
	return err
}

func setPasswordValueOnPage(page *rod.Page, value string) error {
	_, err := page.Eval(`(value) => {
		const nodes = [];
		const pushIf = (selector) => {
			const node = document.querySelector(selector);
			if (node) nodes.push(node);
		};

		pushIf('input[name="password"]');
		pushIf('input[data-loginname="loginPassword"]');
		pushIf('input.dlpwd[type="password"]');
		pushIf('#pwdtext');

		if (!nodes.length) {
			throw new Error("password inputs not found");
		}

		const applyValue = (node, nextValue) => {
			const proto = node instanceof HTMLInputElement ? HTMLInputElement.prototype : HTMLTextAreaElement.prototype;
			const setter = Object.getOwnPropertyDescriptor(proto, "value")?.set;
			if (setter) {
				setter.call(node, nextValue);
			} else {
				node.value = nextValue;
			}

			node.dispatchEvent(new KeyboardEvent("keydown", { bubbles: true, key: "a" }));
			node.dispatchEvent(new KeyboardEvent("keypress", { bubbles: true, key: "a" }));
			node.dispatchEvent(new InputEvent("input", { bubbles: true, data: nextValue, inputType: "insertText" }));
			node.dispatchEvent(new KeyboardEvent("keyup", { bubbles: true, key: "a" }));
			node.dispatchEvent(new Event("change", { bubbles: true }));
			node.dispatchEvent(new Event("blur", { bubbles: true }));
		};

		for (const node of nodes) {
			try {
				node.focus();
			} catch (_) {}
			applyValue(node, value);
		}

		return true;
	}`, value)
	return err
}

func verifyInputValueLengthOnPage(page *rod.Page, selectors []string, expected int) (bool, int, error) {
	result, err := page.Eval(`(selectors) => {
		for (const selector of selectors) {
			const node = document.querySelector(selector);
			if (node && typeof node.value === "string") {
				return node.value.length;
			}
		}
		return -1;
	}`, selectors)
	if err != nil {
		return false, 0, err
	}
	actual := int(result.Value.Int())
	if actual < 0 {
		return false, actual, errors.New("input not found")
	}
	return actual == expected, actual, nil
}

func clickElementOnPage(page *rod.Page, selectors []string) error {
	_, err := page.Eval(`(selectors) => {
		const fireMouseSequence = (node) => {
			const events = ["mouseover", "mousedown", "mouseup", "click"];
			for (const type of events) {
				node.dispatchEvent(new MouseEvent(type, {
					bubbles: true,
					cancelable: true,
					view: window
				}));
			}
		};

		for (const selector of selectors) {
			const node = document.querySelector(selector);
			if (node) {
				try {
					fireMouseSequence(node);
				} catch (_) {}
				try {
					node.click();
				} catch (_) {}

				const loginBox = node.closest('.j-power-btn.loginbox');
				if (loginBox && loginBox !== node) {
					try {
						fireMouseSequence(loginBox);
					} catch (_) {}
				}
				return true;
			}
		}
		throw new Error("click target not found");
	}`, selectors)
	return err
}

func (s *MailService) waitForLoginSuccessLocked(ctx context.Context, page *rod.Page, timeout time.Duration) (*LoginStatus, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		status, err := s.checkLoginStatusLocked(ctx, page)
		if err == nil && status.LoggedIn {
			return status, nil
		}

		if msg, msgErr := s.detectLoginErrorMessage(ctx, page); msgErr == nil && strings.TrimSpace(msg) != "" {
			s.logStep("login", "login page error message: "+msg)
			return &LoginStatus{
				LoggedIn: false,
				Message:  msg,
			}, nil
		}

		time.Sleep(500 * time.Millisecond)
	}
	return &LoginStatus{
		LoggedIn: false,
		Message:  "自动登录后仍未检测到 #dvNavContainer，请在浏览器中手动完成登录。",
	}, nil
}

func (s *MailService) detectLoginErrorMessage(ctx context.Context, page *rod.Page) (string, error) {
	s.logStep("login", "checking login page for error messages")

	if hasForm, _ := hasLoginForm(page); hasForm {
		if msg, err := detectErrorTextOnPage(page); err == nil && strings.TrimSpace(msg) != "" {
			return msg, nil
		}
	}

	iframes, err := page.Elements("iframe")
	if err != nil {
		return "", err
	}

	for idx, iframe := range iframes {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}

		framePage, ferr := iframe.Frame()
		if ferr != nil || framePage == nil {
			continue
		}
		hasForm, ferr2 := hasLoginForm(framePage)
		if ferr2 != nil || !hasForm {
			continue
		}

		msg, derr := detectErrorTextOnPage(framePage)
		if derr != nil {
			s.logStep("login", fmt.Sprintf("detect login error in iframe %d failed: %v", idx, derr))
			continue
		}
		if strings.TrimSpace(msg) != "" {
			s.logStep("login", fmt.Sprintf("found login error text in iframe %d", idx))
			return msg, nil
		}
	}

	return "", nil
}

func hasLoginForm(page *rod.Page) (bool, error) {
	username, err := firstElement(page,
		`input[name="email"]`,
		`input[data-loginname="loginEmail"]`,
		`input[data-type="email"]`,
	)
	if err != nil || username == nil {
		return false, err
	}
	password, err := firstElement(page,
		`input[type="password"]`,
		`input[name="password"]`,
		`input[data-loginname="loginPassword"]`,
	)
	if err != nil || password == nil {
		return false, err
	}
	return true, nil
}

func detectErrorTextOnPage(page *rod.Page) (string, error) {
	errorSelectors := []string{
		`.ferrorhead`,
		`.j-error`,
		`.u-loginerr`,
		`.errmsg`,
		`.error`,
		`#errorMsg`,
		`[data-error]`,
	}

	for _, selector := range errorSelectors {
		elements, err := page.Elements(selector)
		if err != nil {
			continue
		}
		for _, el := range elements {
			text, textErr := el.Text()
			if textErr != nil {
				continue
			}
			trimmed := strings.TrimSpace(text)
			if trimmed != "" {
				return trimmed, nil
			}
		}
	}

	result, err := page.Eval(`() => {
		const textMatchers = ["密码", "账号", "登录失败", "错误", "异常", "验证码", "滑块", "校验"];
		const nodes = Array.from(document.querySelectorAll("div, span, p, label"));
		for (const node of nodes) {
			const text = (node.textContent || "").trim();
			if (!text) continue;
			if (text.length > 80) continue;
			if (textMatchers.some(keyword => text.includes(keyword))) {
				return text;
			}
		}
		return "";
	}`)
	if err != nil {
		return "", err
	}

	return result.Value.Str(), nil
}

func inspectAttachmentUploadState(page *rod.Page, fileNames []string) (int, string, error) {
	result, err := page.Eval(`(fileNames) => {
		const items = Array.from(document.querySelectorAll('div[id$="_attachContent"] > div, div#attachContent > div, div.bs0 div.G0'));
		const summaries = [];
		let uploadedCount = 0;
		const doneKeywords = ["上传完成", "已上传", "上传成功"];
		const uploadingKeywords = ["扫描中", "上传中", "已完成", "%", "处理中", "转换中"];
		const errorKeywords = ["失败", "错误", "异常", "超限", "无法", "不能"];

		for (const item of items) {
			const title = (item.getAttribute("title") || "").trim();
			const nameNode = item.querySelector('.o0');
			const nameText = (nameNode?.textContent || "").trim();
			const text = (item.textContent || "").replace(/\s+/g, " ").trim();
			let phase = "pending";
			if (doneKeywords.some(keyword => text.includes(keyword))) {
				phase = "done";
			} else if (errorKeywords.some(keyword => text.includes(keyword))) {
				phase = "error";
			} else if (uploadingKeywords.some(keyword => text.includes(keyword))) {
				phase = "uploading";
			}
			summaries.push({
				title,
				name: nameText,
				text,
				phase
			});
		}

		for (const fileName of fileNames) {
			const matched = summaries.find((item) => {
				const sameName = item.title === fileName || item.name === fileName || item.text.includes(fileName);
				return sameName && item.phase === "done";
			});
			if (matched) {
				uploadedCount++;
			}
		}

		return JSON.stringify({
			uploadedCount,
			items: summaries
		});
	}`, fileNames)
	if err != nil {
		return 0, "", err
	}

	raw := strings.TrimSpace(result.Value.Str())
	if raw == "" {
		return 0, "no-attachment-items", nil
	}

	type attachmentItemSnapshot struct {
		Title string `json:"title"`
		Name  string `json:"name"`
		Text  string `json:"text"`
		Phase string `json:"phase"`
	}
	type attachmentSnapshot struct {
		UploadedCount int                      `json:"uploadedCount"`
		Items         []attachmentItemSnapshot `json:"items"`
	}

	var snapshot attachmentSnapshot
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		return 0, raw, nil
	}

	if len(snapshot.Items) == 0 {
		return snapshot.UploadedCount, "no-attachment-items", nil
	}

	parts := make([]string, 0, len(snapshot.Items))
	for _, item := range snapshot.Items {
		name := item.Name
		if name == "" {
			name = item.Title
		}
		if name == "" {
			name = "<unknown>"
		}

		text := item.Text
		if len(text) > 120 {
			text = text[:120] + "..."
		}
		parts = append(parts, fmt.Sprintf("%s [%s] => %s", name, item.Phase, text))
	}

	return snapshot.UploadedCount, strings.Join(parts, " | "), nil
}

func collectAttachmentPageDebugState(page *rod.Page) (string, error) {
	info, infoErr := page.Info()
	url := "<unknown>"
	if infoErr == nil && strings.TrimSpace(info.URL) != "" {
		url = info.URL
	}

	result, err := page.Eval(`() => {
		const textOf = (selector) => {
			return Array.from(document.querySelectorAll(selector))
				.map((node) => (node.textContent || "").replace(/\s+/g, " ").trim())
				.filter(Boolean)
				.slice(0, 5);
		};

		return JSON.stringify({
			readyState: document.readyState,
			title: document.title || "",
			iframeCount: document.querySelectorAll("iframe").length,
			fileInputCount: document.querySelectorAll('input.O0[type="file"][multiple], input[type="file"][multiple]').length,
			attachAreaCount: document.querySelectorAll('div[id$="_attachArea"], div.bs0').length,
			attachContentCount: document.querySelectorAll('div[id$="_attachContent"] > div, div#attachContent > div, div.bs0 div.G0').length,
			progressTexts: textOf('div[id$="_attachProgress"], .cH0'),
			hintTexts: textOf('div[id$="_attachArea"] .M0, div.bs0 .M0'),
			bodyTextSample: ((document.body && document.body.innerText) || "").replace(/\s+/g, " ").trim().slice(0, 300)
		});
	}`)
	if err != nil {
		if infoErr != nil {
			return "", fmt.Errorf("page info error: %v; eval error: %w", infoErr, err)
		}
		return fmt.Sprintf("url=%s eval-error=%v", url, err), nil
	}

	raw := strings.TrimSpace(result.Value.Str())
	if raw == "" {
		return fmt.Sprintf("url=%s raw=<empty>", url), nil
	}

	type attachmentPageDebugState struct {
		ReadyState         string   `json:"readyState"`
		Title              string   `json:"title"`
		IframeCount        int      `json:"iframeCount"`
		FileInputCount     int      `json:"fileInputCount"`
		AttachAreaCount    int      `json:"attachAreaCount"`
		AttachContentCount int      `json:"attachContentCount"`
		ProgressTexts      []string `json:"progressTexts"`
		HintTexts          []string `json:"hintTexts"`
		BodyTextSample     string   `json:"bodyTextSample"`
	}

	var state attachmentPageDebugState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return fmt.Sprintf("url=%s raw=%s", url, raw), nil
	}

	return fmt.Sprintf(
		"url=%s ready=%s title=%q iframes=%d fileInputs=%d attachAreas=%d attachItems=%d progress=%q hints=%q body=%q",
		url,
		displayValue(state.ReadyState, "<empty>"),
		state.Title,
		state.IframeCount,
		state.FileInputCount,
		state.AttachAreaCount,
		state.AttachContentCount,
		strings.Join(state.ProgressTexts, " || "),
		strings.Join(state.HintTexts, " || "),
		state.BodyTextSample,
	), nil
}

func detectAttachmentUploadError(page *rod.Page) (string, error) {
	result, err := page.Eval(`() => {
		const keywords = [
			"上传失败",
			"附件上传失败",
			"上传出错",
			"上传错误",
			"文件过大",
			"文件大小超过限制",
			"超过限制",
			"超出限制",
			"超限",
			"网络异常",
			"上传异常",
		];
		const ignoreTexts = [
			"为避免附件过大导致邮件发送失败",
			"若被删除或过期，收件人将无法下载",
			"开通会员，享受超大附件50天内有效特权",
		];
		const nodes = Array.from(document.querySelectorAll(
			'div[id$="_attachContent"] > div, div#attachContent > div, div.bs0 div.G0, div[id$="_attachProgress"], .cH0, .nui-txt-err, .error, .errmsg'
		));
		for (const node of nodes) {
			const text = (node.textContent || "").replace(/\s+/g, " ").trim();
			if (!text || text.length > 200) {
				continue;
			}
			if (ignoreTexts.some(ignore => text.includes(ignore))) {
				continue;
			}
			if (keywords.some(keyword => text.includes(keyword))) {
				return text;
			}
		}
		return "";
	}`)
	if err != nil {
		return "", err
	}
	return result.Value.Str(), nil
}

func normalizeAndValidateSendMailInput(input SendMailInput) (SendMailInput, error) {
	input.To = strings.TrimSpace(strings.ReplaceAll(input.To, "；", ";"))
	input.Subject = strings.TrimSpace(input.Subject)
	input.Content = strings.TrimSpace(input.Content)

	if input.To == "" {
		return SendMailInput{}, errors.New("收件人不能为空")
	}
	if input.Subject == "" {
		return SendMailInput{}, errors.New("主题不能为空")
	}
	if input.Content == "" {
		return SendMailInput{}, errors.New("内容不能为空")
	}

	parts := strings.Split(input.To, ";")
	normalizedRecipients := make([]string, 0, len(parts))
	validCount := 0
	for _, part := range parts {
		addr := strings.TrimSpace(part)
		if addr == "" {
			continue
		}
		if _, err := mail.ParseAddress(addr); err != nil {
			return SendMailInput{}, fmt.Errorf("邮箱格式不正确: %s", addr)
		}
		normalizedRecipients = append(normalizedRecipients, addr)
		validCount++
	}
	if validCount == 0 {
		return SendMailInput{}, errors.New("至少需要一个有效的收件人邮箱")
	}

	input.To = strings.Join(normalizedRecipients, ";")
	return input, nil
}

func normalizeAndValidateSendMailWithBigAttachmentInput(input SendMailWithBigAttachmentInput) (SendMailInput, []string, error) {
	mailInput, err := normalizeAndValidateSendMailInput(SendMailInput{
		To:      input.To,
		Subject: input.Subject,
		Content: input.Content,
	})
	if err != nil {
		return SendMailInput{}, nil, err
	}

	if len(input.AttachmentPaths) == 0 {
		return SendMailInput{}, nil, errors.New("附件不能为空")
	}
	if len(input.AttachmentPaths) > maxBigAttachmentCount {
		return SendMailInput{}, nil, fmt.Errorf("附件数量不能超过 %d 个", maxBigAttachmentCount)
	}

	normalizedPaths := make([]string, 0, len(input.AttachmentPaths))
	for _, rawPath := range input.AttachmentPaths {
		path := strings.TrimSpace(rawPath)
		if path == "" {
			return SendMailInput{}, nil, errors.New("附件路径不能为空")
		}

		absPath, err := filepath.Abs(path)
		if err != nil {
			return SendMailInput{}, nil, fmt.Errorf("解析附件路径失败: %s: %w", path, err)
		}

		info, err := os.Stat(absPath)
		if err != nil {
			return SendMailInput{}, nil, fmt.Errorf("附件不存在或不可访问: %s: %w", absPath, err)
		}
		if info.IsDir() {
			return SendMailInput{}, nil, fmt.Errorf("附件路径不能是目录: %s", absPath)
		}
		if info.Size() > maxBigAttachmentSize {
			return SendMailInput{}, nil, fmt.Errorf("附件超过 500MB 限制: %s", absPath)
		}

		normalizedPaths = append(normalizedPaths, absPath)
	}

	return mailInput, normalizedPaths, nil
}

func normalizeLoginUsername(username string) string {
	username = strings.TrimSpace(username)
	if strings.HasSuffix(strings.ToLower(username), "@163.com") {
		return username[:len(username)-len("@163.com")]
	}
	return username
}

func (s *MailService) logStep(flow string, message string) {
	s.cfg.Logger.Printf("[%s] %s", flow, message)
}

func displayValue(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
