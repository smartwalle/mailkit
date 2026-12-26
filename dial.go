package mailkit

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"
)

const (
	// dialTimeout 建立 TCP 连接的超时时间。
	dialTimeout = 10 * time.Second

	// handshakeTimeout 完成 SMTP 握手（问候语、EHLO、STARTTLS、认证）的超时时间。
	// 部分邮箱服务端的 220 问候语返回较慢，这里留出更宽松的时间。
	handshakeTimeout = 30 * time.Second
)

// DefaultDialer 建立普通 SMTP 连接：先明文建连并完成 EHLO，服务端宣告
// STARTTLS 时再升级为 TLS，然后完成 AUTH 认证。
//
// 适用于 25（SMTP）或 587（submission）端口，也是 NewClient 的默认 Dialer；
// 465（SMTPS）端口请使用 TLSDialer。
func DefaultDialer(ctx context.Context, username, password, host, port string, tlsConfig *tls.Config) (*SMTPClient, error) {
	var addr = fmt.Sprintf("%s:%s", host, port)
	if tlsConfig == nil {
		tlsConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	}
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// 握手阶段设置整体超时，避免服务端不返回 220 问候语时一直阻塞。
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("mailkit: failed to read server greeting: %w", err)
	}
	if err = c.Hello("localhost"); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mailkit: EHLO failed: %w", err)
	}
	if ok, _ := c.Extension("STARTTLS"); ok {
		// 每个连接使用独立的 TLS 配置，避免并发握手共享同一个配置对象。
		if err = c.StartTLS(tlsConfig.Clone()); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("mailkit: STARTTLS failed: %w", err)
		}
	}
	if ok, authMethod := c.Extension("AUTH"); ok {
		var auth smtp.Auth
		auth, err = authMechanism(authMethod, username, password, host)
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		if err = c.Auth(auth); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("mailkit: authentication failed: %w", err)
		}
	}
	// 握手完成后清除超时，之后的会话读写由调用方控制。
	_ = conn.SetDeadline(time.Time{})
	return &SMTPClient{Client: c, Conn: conn}, nil
}

// authMechanism 按服务端宣告的认证方式选择具体的认证实现。
//
// 按 LOGIN、PLAIN、CRAM-MD5 的优先顺序选择：LOGIN 只有用户名、密码两轮问答，
// 不涉及 smtp.PlainAuth 的 host 校验和 authzid 语义。
func authMechanism(auth, username, password, host string) (smtp.Auth, error) {
	switch {
	case strings.Contains(auth, "LOGIN"):
		return LoginAuth(username, password), nil
	case strings.Contains(auth, "PLAIN"):
		return smtp.PlainAuth("", username, password, host), nil
	case strings.Contains(auth, "CRAM-MD5"):
		return smtp.CRAMMD5Auth(username, password), nil
	}
	return nil, fmt.Errorf("mailkit: unsupported authentication mechanism: %s", auth)
}

// TLSDialer 建立隐式 TLS（SMTPS）连接：TCP 建连后立即进行 TLS 握手，
// 之后在 TLS 连接上完成 EHLO 和 AUTH 认证，全程没有明文阶段。
//
// 适用于 465（SMTPS）端口，调用 NewClient 时通过 WithDialer(TLSDialer) 指定；
// 25 或 587（submission）端口请使用 DefaultDialer。
func TLSDialer(ctx context.Context, username, password, host, port string, tlsConfig *tls.Config) (*SMTPClient, error) {
	var addr = fmt.Sprintf("%s:%s", host, port)
	if tlsConfig == nil {
		tlsConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	}
	raw, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))

	conn := tls.Client(raw, tlsConfig.Clone())
	if err = conn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		_ = raw.Close()
		return nil, fmt.Errorf("mailkit: TLS handshake failed: %w", err)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("mailkit: failed to read server greeting: %w", err)
	}
	if err = c.Hello("localhost"); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mailkit: EHLO failed: %w", err)
	}
	if ok, authMethod := c.Extension("AUTH"); ok {
		var auth smtp.Auth
		auth, err = authMechanism(authMethod, username, password, host)
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		if err = c.Auth(auth); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("mailkit: authentication failed: %w", err)
		}
	}
	_ = raw.SetDeadline(time.Time{})
	return &SMTPClient{Client: c, Conn: conn}, nil
}
