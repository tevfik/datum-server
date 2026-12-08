package email

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

type EmailSender struct {
	apiKey      string
	fromAddress string
	publicURL   string
	client      *http.Client

	smtpHost string
	smtpPort int
	smtpUser string
	smtpPass string
	smtpFrom string
}

func NewEmailSender(publicURL string) *EmailSender {
	apiKey := os.Getenv("RESEND_API_KEY")
	fromAddress := os.Getenv("EMAIL_FROM")

	smtpPort := 465
	if p := os.Getenv("SMTP_PORT"); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			smtpPort = n
		}
	}

	smtpUser := os.Getenv("SMTP_USER")
	smtpFrom := os.Getenv("SMTP_FROM")
	if smtpFrom == "" {
		smtpFrom = smtpUser
	}

	if publicURL == "" {
		publicURL = "http://localhost:8000"
		log.Warn().Msgf("Public URL is empty. Using default: %s", publicURL)
	}

	s := &EmailSender{
		apiKey:      apiKey,
		fromAddress: fromAddress,
		publicURL:   publicURL,
		client:      &http.Client{Timeout: 10 * time.Second},

		smtpHost: os.Getenv("SMTP_HOST"),
		smtpPort: smtpPort,
		smtpUser: smtpUser,
		smtpPass: os.Getenv("SMTP_PASS"),
		smtpFrom: smtpFrom,
	}

	if fromAddress == "" {
		s.fromAddress = "onboarding@resend.dev" // Default for testing
		if !s.smtpReady() {
			log.Warn().Msgf("EMAIL_FROM is not set. Using default: %s", s.fromAddress)
		}
	}

	if s.smtpReady() {
		log.Info().
			Str("host", s.smtpHost).
			Int("port", s.smtpPort).
			Str("from", s.smtpFrom).
			Msg("Email transport: SMTP")
	} else if apiKey != "" {
		log.Info().Msg("Email transport: Resend API")
	} else {
		log.Warn().Msg("No email transport configured (SMTP_* unset and RESEND_API_KEY empty). Email sending will fail.")
	}

	return s
}

func (s *EmailSender) smtpReady() bool {
	return s.smtpHost != "" && s.smtpUser != "" && s.smtpPass != ""
}

func sanitizeHeader(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	return v
}

func (s *EmailSender) SendResetEmail(to, token string) error {
	resetLink := fmt.Sprintf("%s/reset-password?token=%s", s.publicURL, token)

	subject := "Reset your Datum Password"
	htmlContent := fmt.Sprintf(`
		<div style="font-family: sans-serif; max-width: 600px; margin: 0 auto;">
			<h2>Password Reset Request</h2>
			<p>You requested a password reset for your Datum account.</p>
			<p>Click the button below to reset your password. This link is valid for 1 hour.</p>
			<a href="%s" style="display: inline-block; background-color: #007bff; color: white; padding: 10px 20px; text-decoration: none; border-radius: 5px;">Reset Password</a>
			<p>Or copy this link: <br> <a href="%s">%s</a></p>
			<p>If you didn't request this, please ignore this email.</p>
		</div>
	`, resetLink, resetLink, resetLink)

	if s.smtpReady() {
		smtpErr := s.sendSMTP(to, subject, htmlContent)
		if smtpErr == nil {
			return nil
		}
		if s.apiKey != "" {
			log.Warn().Err(smtpErr).Str("to", to).Msg("SMTP send failed, falling back to Resend")
			resendErr := s.sendResend(to, subject, htmlContent)
			if resendErr == nil {
				return nil
			}
			return fmt.Errorf("smtp failed (%v); resend fallback failed: %w", smtpErr, resendErr)
		}
		return smtpErr
	}

	if s.apiKey == "" {
		log.Warn().Str("to", to).Str("token", token).Msg("Skipping email send (No API Key). Check logs for token.")
		return nil // Don't block the flow, just log
	}

	return s.sendResend(to, subject, htmlContent)
}

func (s *EmailSender) sendSMTP(to, subject, html string) error {
	from := sanitizeHeader(s.smtpFrom)
	cleanTo := sanitizeHeader(to)
	cleanSubject := sanitizeHeader(subject)

	addr := net.JoinHostPort(s.smtpHost, strconv.Itoa(s.smtpPort))
	tlsCfg := &tls.Config{
		ServerName: s.smtpHost,
		MinVersion: tls.VersionTLS12,
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var (
		conn net.Conn
		err  error
	)
	if s.smtpPort == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	c, err := smtp.NewClient(conn, s.smtpHost)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp client: %w", err)
	}
	defer c.Close()

	if s.smtpPort != 465 {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		}
	}

	if ok, _ := c.Extension("AUTH"); ok {
		if err := c.Auth(smtp.PlainAuth("", s.smtpUser, s.smtpPass, s.smtpHost)); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}

	if err := c.Mail(from); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	if err := c.Rcpt(cleanTo); err != nil {
		return fmt.Errorf("smtp rcpt to: %w", err)
	}

	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}

	normalizedBody := strings.ReplaceAll(strings.ReplaceAll(html, "\r\n", "\n"), "\n", "\r\n")

	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: Datum <%s>\r\n", from)
	fmt.Fprintf(&msg, "To: %s\r\n", cleanTo)
	fmt.Fprintf(&msg, "Subject: %s\r\n", cleanSubject)
	fmt.Fprintf(&msg, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
	msg.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
	msg.WriteString(normalizedBody)

	if _, err := w.Write(msg.Bytes()); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	if err := c.Quit(); err != nil {
		return fmt.Errorf("smtp quit: %w", err)
	}

	log.Info().Str("to", cleanTo).Msg("Password reset email sent successfully (SMTP)")
	return nil
}

func (s *EmailSender) sendResend(to, subject, htmlContent string) error {
	payload := map[string]interface{}{
		"from":    s.fromAddress,
		"to":      []string{to},
		"subject": subject,
		"html":    htmlContent,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal email payload: %w", err)
	}

	req, err := http.NewRequest("POST", "https://api.resend.com/emails", bytes.NewBuffer(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send email request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		var errorResponse map[string]interface{}
		// Try to parse JSON error
		if err := json.NewDecoder(resp.Body).Decode(&errorResponse); err == nil {
			// If message field exists, use it
			if msg, ok := errorResponse["message"].(string); ok {
				return fmt.Errorf("email API error: %s (status: %d)", msg, resp.StatusCode)
			}
			// Or just log the whole map
			return fmt.Errorf("email API error: %v (status: %d)", errorResponse, resp.StatusCode)
		}
		// Fallback for non-JSON or unparseable errors
		return fmt.Errorf("email API returned status: %d", resp.StatusCode)
	}

	log.Info().Str("to", to).Msg("Password reset email sent successfully")
	return nil
}
