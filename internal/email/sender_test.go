package email

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MockRoundTripper for capturing requests
type MockRoundTripper struct {
	CapturedRequest *http.Request
	Response        *http.Response
	Err             error
}

func (m *MockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	m.CapturedRequest = req
	return m.Response, m.Err
}

func TestNewEmailSender(t *testing.T) {
	t.Setenv("SMTP_HOST", "")
	t.Setenv("SMTP_PORT", "")
	t.Setenv("SMTP_USER", "")
	t.Setenv("SMTP_PASS", "")
	t.Setenv("SMTP_FROM", "")
	t.Setenv("RESEND_API_KEY", "")
	t.Setenv("EMAIL_FROM", "")

	sender := NewEmailSender("")
	assert.Equal(t, "onboarding@resend.dev", sender.fromAddress)
	assert.Equal(t, "http://localhost:8000", sender.publicURL)
	assert.Empty(t, sender.apiKey)
	assert.False(t, sender.smtpReady())

	// Test with Resend env vars
	t.Setenv("RESEND_API_KEY", "re_123")
	t.Setenv("EMAIL_FROM", "test@datum.com")

	sender = NewEmailSender("https://datum.com")
	assert.Equal(t, "re_123", sender.apiKey)
	assert.Equal(t, "test@datum.com", sender.fromAddress)
	assert.Equal(t, "https://datum.com", sender.publicURL)
	assert.NotNil(t, sender.client)
	assert.False(t, sender.smtpReady())
}

func TestNewEmailSender_SMTPConfig(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")
	t.Setenv("EMAIL_FROM", "")
	t.Setenv("SMTP_HOST", "smtp.example.com")
	t.Setenv("SMTP_PORT", "")
	t.Setenv("SMTP_USER", "mailer@example.com")
	t.Setenv("SMTP_PASS", "secret")
	t.Setenv("SMTP_FROM", "")

	sender := NewEmailSender("https://datum.example.com")
	assert.True(t, sender.smtpReady())
	assert.Equal(t, 465, sender.smtpPort)
	assert.Equal(t, "mailer@example.com", sender.smtpFrom)

	t.Setenv("SMTP_PORT", "587")
	t.Setenv("SMTP_FROM", "noreply@example.com")
	sender = NewEmailSender("https://datum.example.com")
	assert.True(t, sender.smtpReady())
	assert.Equal(t, 587, sender.smtpPort)
	assert.Equal(t, "noreply@example.com", sender.smtpFrom)
}

func TestSendResetEmail_SkipIfNoKey(t *testing.T) {
	sender := &EmailSender{
		apiKey: "", // Empty key
	}

	err := sender.SendResetEmail("user@example.com", "token123")
	assert.NoError(t, err) // Should return nil (skip)
}

func TestSendResetEmail_Success(t *testing.T) {
	// Setup mock response
	mockResp := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(bytes.NewBufferString(`{"id":"email_123"}`)),
	}
	mockTransport := &MockRoundTripper{Response: mockResp}

	sender := &EmailSender{
		apiKey:      "re_test_key",
		fromAddress: "test@datum.com",
		publicURL:   "http://localhost:8000",
		client:      &http.Client{Transport: mockTransport},
	}

	err := sender.SendResetEmail("user@example.com", "token123")
	assert.NoError(t, err)

	// Verify request
	req := mockTransport.CapturedRequest
	assert.NotNil(t, req)
	assert.Equal(t, "POST", req.Method)
	assert.Equal(t, "https://api.resend.com/emails", req.URL.String())
	assert.Equal(t, "Bearer re_test_key", req.Header.Get("Authorization"))
	assert.Equal(t, "application/json", req.Header.Get("Content-Type"))

	// Verify payload
	var payload map[string]interface{}
	json.NewDecoder(req.Body).Decode(&payload)
	assert.Equal(t, "test@datum.com", payload["from"])
	assert.Equal(t, "user@example.com", payload["to"].([]interface{})[0])
	assert.Contains(t, payload["html"], "token123")
}

func TestSendResetEmail_APIError(t *testing.T) {
	// Setup mock error response
	mockResp := &http.Response{
		StatusCode: 400,
		Body:       io.NopCloser(bytes.NewBufferString(`{"message":"Invalid API Key"}`)),
	}
	mockTransport := &MockRoundTripper{Response: mockResp}

	sender := &EmailSender{
		apiKey:      "re_test_key",
		fromAddress: "test@datum.com",
		publicURL:   "http://localhost:8000",
		client:      &http.Client{Transport: mockTransport},
	}

	err := sender.SendResetEmail("user@example.com", "token123")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "email API error: Invalid API Key")
}

func TestSendResetEmail_SMTP_Success(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	var (
		mu          sync.Mutex
		capturedMsg string
		wg          sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		writeLine := func(line string) {
			fmt.Fprintf(conn, "%s\r\n", line)
		}

		writeLine("220 localhost ESMTP")
		inData := false
		var dataBuf bytes.Buffer
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				break
			}
			if inData {
				if line == ".\r\n" || line == ".\n" {
					inData = false
					mu.Lock()
					capturedMsg = dataBuf.String()
					mu.Unlock()
					writeLine("250 OK")
					continue
				}
				dataBuf.WriteString(line)
				continue
			}

			upper := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				writeLine("250-SIZE 1024")
				writeLine("250 OK")
			case strings.HasPrefix(upper, "MAIL FROM"):
				writeLine("250 OK")
			case strings.HasPrefix(upper, "RCPT TO"):
				writeLine("250 OK")
			case upper == "DATA":
				inData = true
				writeLine("354 End data with <CR><LF>.<CR><LF>")
			case upper == "QUIT":
				writeLine("221 Bye")
				return
			default:
				writeLine("250 OK")
			}
		}
	}()

	sender := &EmailSender{
		publicURL: "https://datum.example.com",
		smtpHost:  "127.0.0.1",
		smtpPort:  port,
		smtpUser:  "sender@example.com",
		smtpPass:  "secret",
		smtpFrom:  "sender@example.com",
	}

	err = sender.SendResetEmail("user@example.com", "token123")
	assert.NoError(t, err)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, capturedMsg, "From: Datum <sender@example.com>\r\n")
	assert.Contains(t, capturedMsg, "To: user@example.com\r\n")
	assert.Contains(t, capturedMsg, "Subject: Reset your Datum Password\r\n")
	assert.Contains(t, capturedMsg, "Date: ")
	assert.Contains(t, capturedMsg, "Content-Type: text/html; charset=UTF-8\r\n")
	assert.Contains(t, capturedMsg, "token123")
	assert.NotContains(t, capturedMsg, "\r\r\n")
}

func TestSendResetEmail_SMTP_FallbackToResend(t *testing.T) {
	// Get an unused port by listening and closing immediately
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	ln.Close()

	// Case 1: Fallback succeeds
	mockRespOK := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(bytes.NewBufferString(`{"id":"email_fallback"}`)),
	}
	mockTransportOK := &MockRoundTripper{Response: mockRespOK}

	sender := &EmailSender{
		apiKey:      "re_test_key",
		fromAddress: "fallback@example.com",
		publicURL:   "https://datum.example.com",
		client:      &http.Client{Transport: mockTransportOK},
		smtpHost:    "127.0.0.1",
		smtpPort:    port,
		smtpUser:    "sender@example.com",
		smtpPass:    "secret",
		smtpFrom:    "sender@example.com",
	}

	err = sender.SendResetEmail("user@example.com", "token123")
	assert.NoError(t, err)
	assert.NotNil(t, mockTransportOK.CapturedRequest)

	// Case 2: Both fail -> combined error preserves SMTP error
	mockRespErr := &http.Response{
		StatusCode: 401,
		Body:       io.NopCloser(bytes.NewBufferString(`{"message":"API key is invalid"}`)),
	}
	sender.client = &http.Client{Transport: &MockRoundTripper{Response: mockRespErr}}

	err = sender.SendResetEmail("user@example.com", "token123")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "smtp failed")
	assert.Contains(t, err.Error(), "resend fallback failed")
}

func TestSanitizeHeader(t *testing.T) {
	assert.Equal(t, "user@example.comBcc: evil@attacker.com", sanitizeHeader("user@example.com\r\nBcc: evil@attacker.com"))
	assert.Equal(t, "normal subject", sanitizeHeader("normal subject"))
}
