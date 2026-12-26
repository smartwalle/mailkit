package mailkit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"time"

	"github.com/smartwalle/reuse"
)

// 连接池的默认参数。
const (
	// defaultMaxIdle 池中保留的空闲连接数。
	defaultMaxIdle = 5

	// defaultMaxActive 池中同时存在的连接数上限。
	defaultMaxActive = 10
)

// ErrDeliveryUnknown 表示邮件内容已经发出，但没有收到服务端的确认，投递结果未知。
// 出现该错误时邮件有可能已经投递，调用方重试前需要考虑重复发送的风险。
var ErrDeliveryUnknown = errors.New("mailkit: mail delivery status is unknown")

// Dialer 定义建立 SMTP 连接的函数。
type Dialer func(ctx context.Context, username, password, host, port string, tls *tls.Config) (*SMTPClient, error)

type SMTPClient struct {
	*smtp.Client

	// Conn 是底层的网络连接，用于设置读写超时。
	// 使用自定义 Dialer 时需要自行赋值，否则不会设置超时。
	Conn net.Conn
}

// Close 关闭 SMTP 连接。
//
// 连接池淘汰连接时调用的就是该方法：服务端可能已经无响应，
// 此时 smtp.Quit() 会一直等待服务端的 221 响应，并且失败时不会关闭
// 底层 TCP 连接（会泄漏文件描述符），因此这里直接关闭连接。
// 需要优雅退出时调用 Quit。
func (c *SMTPClient) Close() error {
	return c.Client.Close()
}

// Quit 向服务端发送 QUIT 指令后关闭连接。
// 无论服务端是否响应，都会确保底层连接被关闭。
func (c *SMTPClient) Quit() error {
	defer func() {
		_ = c.Client.Text.Close()
	}()
	return c.Client.Quit()
}

// SetDeadline 设置底层连接的读写超时，d 为 0 时清除超时。
func (c *SMTPClient) SetDeadline(d time.Duration) {
	if c.Conn == nil {
		return
	}
	if d <= 0 {
		_ = c.Conn.SetDeadline(time.Time{})
		return
	}
	_ = c.Conn.SetDeadline(time.Now().Add(d))
}

type Option func(c *Client)

// WithDialer 设置自定义的连接函数。
func WithDialer(dialer Dialer) Option {
	return func(c *Client) {
		c.dialer = dialer
	}
}

// WithMaxIdle 设置连接池中保留的空闲连接数上限。
func WithMaxIdle(idle int) Option {
	return func(c *Client) {
		c.opts = append(c.opts, reuse.WithMaxIdle(idle))
	}
}

// WithMaxActive 设置连接池中同时存在的连接数上限。
func WithMaxActive(active int) Option {
	return func(c *Client) {
		c.opts = append(c.opts, reuse.WithMaxActive(active))
	}
}

// WithIdleTimeout 设置空闲连接的存活时间，超时的连接会被关闭。
func WithIdleTimeout(timeout time.Duration) Option {
	return func(c *Client) {
		c.opts = append(c.opts, reuse.WithIdleTimeout(timeout))
	}
}

// WithMaxLifetime 设置连接的最大存活时间，超时的连接会被关闭并重建。
func WithMaxLifetime(lifetime time.Duration) Option {
	return func(c *Client) {
		c.opts = append(c.opts, reuse.WithMaxLifetime(lifetime))
	}
}

// WithTLSConfig 设置自定义的 TLS 配置。
// 未设置的字段会补充 ServerName 和最低 TLS 版本。
func WithTLSConfig(config *tls.Config) Option {
	return func(c *Client) {
		c.tlsConfig = config
	}
}

// WithInsecureSkipVerify 设置是否跳过 TLS 证书校验，默认不跳过。
// 仅在自签名证书等受控环境下才应该开启。
func WithInsecureSkipVerify(enabled bool) Option {
	return func(c *Client) {
		c.insecureSkipVerify = enabled
	}
}

// WithTimeout 设置 SMTP 会话的读写超时时间，0 表示不设置超时。
// 超时作用于一次完整的发送过程（从 MAIL FROM 到 DATA 结束）。
func WithTimeout(timeout time.Duration) Option {
	return func(c *Client) {
		c.timeout = timeout
	}
}

type Client struct {
	username  string
	password  string
	host      string
	port      string
	tlsConfig *tls.Config
	dialer    Dialer
	timeout   time.Duration

	insecureSkipVerify bool

	opts []reuse.Option
	pool *reuse.Pool[*SMTPClient]
}

// NewClient 创建一个 SMTP 客户端。
//
// 连接池的空闲连接数和并发连接数有默认值，可以通过 WithMaxIdle、
// WithMaxActive 等选项覆盖。
func NewClient(host, port, username, password string, opts ...Option) *Client {
	var c = &Client{}
	c.host = host
	c.port = port
	c.username = username
	c.password = password
	c.opts = append(c.opts, reuse.WithWait(true), reuse.WithMaxIdle(defaultMaxIdle), reuse.WithMaxActive(defaultMaxActive))

	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	if c.tlsConfig == nil {
		c.tlsConfig = &tls.Config{
			ServerName:         host,
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: c.insecureSkipVerify,
		}
	} else {
		// 调用方提供的配置以原样为准，只补齐缺失的字段，不修改调用方的结构体。
		cfg := c.tlsConfig.Clone()
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		if cfg.MinVersion == 0 {
			cfg.MinVersion = tls.VersionTLS12
		}
		cfg.InsecureSkipVerify = cfg.InsecureSkipVerify || c.insecureSkipVerify
		c.tlsConfig = cfg
	}
	if c.dialer == nil {
		c.dialer = DefaultDialer
	}
	c.pool = reuse.New[*SMTPClient](
		func(ctx context.Context) (*SMTPClient, error) {
			return c.dialer(ctx, c.username, c.password, c.host, c.port, c.tlsConfig)
		},
		c.opts...,
	)
	// 复用空闲连接前先探活：SMTP 服务端通常会在空闲一段时间后断开连接，
	// 直接复用会拿到已经失效的连接。探活失败时连接池会关闭该连接并新建。
	c.pool.TestOnBorrow = func(conn *SMTPClient, t time.Time) error {
		if c.timeout > 0 {
			conn.SetDeadline(c.timeout)
			defer conn.SetDeadline(0)
		}
		return conn.Noop()
	}
	return c
}

// Send 发送一封邮件。
//
// ctx 用于控制从连接池获取连接以及建连的等待；连接建立之后，
// SMTP 会话本身的读写不再受 ctx 控制，可以通过 WithTimeout 设置超时。
func (c *Client) Send(ctx context.Context, message *Message) error {
	var receivers = make([]string, 0, len(message.To)+len(message.Cc)+len(message.Bcc))
	receivers = append(append(append(receivers, message.To...), message.Cc...), message.Bcc...)
	for i := 0; i < len(receivers); i++ {
		addr, err := mail.ParseAddress(receivers[i])
		if err != nil {
			return err
		}
		receivers[i] = addr.Address
	}

	if message.From == "" || len(receivers) == 0 {
		return errors.New("mailkit: must specify at least one From address and one To address")
	}
	sender, err := message.parseSender()
	if err != nil {
		return err
	}
	raw, err := message.Bytes()
	if err != nil {
		return err
	}

	elem, err := c.pool.Get(ctx)
	if err != nil {
		return err
	}
	// 发送失败时销毁连接：失败的会话可能停留在 DATA 等中间状态，
	// 放回池中复用会让后续请求连环失败。
	var reusable bool
	defer func() {
		if reusable {
			elem.Release()
		} else {
			_ = elem.Close()
		}
	}()

	conn := elem.Resource()
	if c.timeout > 0 {
		conn.SetDeadline(c.timeout)
		defer conn.SetDeadline(0)
	}
	if err = conn.Mail(sender); err != nil {
		return err
	}
	for _, addr := range receivers {
		if err = conn.Rcpt(addr); err != nil {
			return err
		}
	}
	w, err := conn.Data()
	if err != nil {
		return err
	}
	if _, err = w.Write(raw); err != nil {
		// 结束 DATA 阶段，避免连接停留在数据状态。
		_ = w.Close()
		return err
	}
	if err = w.Close(); err != nil {
		// 邮件内容已经发出，但没有收到服务端的确认，投递结果未知。
		return fmt.Errorf("%w: %s", ErrDeliveryUnknown, err)
	}
	reusable = true
	return nil
}

// Close 关闭连接池，并释放池中的连接。
func (c *Client) Close() error {
	return c.pool.Close()
}
