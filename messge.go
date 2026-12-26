package mailkit

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const (
	maxLineLength      = 76                             // maxLineLength 是 RFC 2045 规定的单行最大长度
	defaultContentType = "text/plain; charset=us-ascii" // defaultContentType 是 RFC 2045 第 5.2 节规定的默认 Content-Type
)

// ErrMissingBoundary 在 multipart 实体未提供 boundary 时返回
var ErrMissingBoundary = errors.New("mailkit: no boundary found for multipart entity")

// ErrMissingContentType 在 MIME 实体缺少 "Content-Type" 头时返回
var ErrMissingContentType = errors.New("mailkit: no Content-Type found for MIME entity")

// Message 是用于承载邮件消息的类型
type Message struct {
	From        string
	ReplyTo     []string
	To          []string
	Bcc         []string
	Cc          []string
	Subject     string
	text        []byte // 纯文本正文（可选）
	html        []byte // HTML 正文（可选）
	Sender      string // 覆盖 From，作为 SMTP 信封发件人（可选）
	Headers     textproto.MIMEHeader
	Attachments []*Attachment
	ReadReceipt []string
}

// part 是 multipart.Part 的可复制表示
type part struct {
	header textproto.MIMEHeader
	body   []byte
}

// NewMessage 创建一个 Message 并返回其指针。
func NewMessage() *Message {
	return &Message{Headers: textproto.MIMEHeader{}}
}

func NewTextMessage(subject string, text string) *Message {
	var m = NewMessage()
	m.Subject = subject
	m.text = []byte(text)
	return m
}

func NewHTMLMessage(subject string, html string) *Message {
	var m = NewMessage()
	m.Subject = subject
	m.html = []byte(html)
	return m
}

// trimReader 是一个自定义的 io.Reader，会去掉开头的空白字符，
// 因为这些空白字符可能导致邮件解析失败。
type trimReader struct {
	reader  io.Reader
	trimmed bool
}

// Read 去掉原始 reader 中的 unicode 空白字符
func (tr *trimReader) Read(buf []byte) (int, error) {
	n, err := tr.reader.Read(buf)
	if err != nil {
		return n, err
	}
	if !tr.trimmed {
		trimmed := bytes.TrimLeftFunc(buf[:n], unicode.IsSpace)
		tr.trimmed = true
		n = copy(buf, trimmed)
	}
	return n, err
}

// NewMessageFromReader 从 io.Reader r 中读取字节流，
// 返回包含解析结果的邮件结构体。
// 该函数要求输入数据符合 RFC 5322 格式。
func NewMessageFromReader(r io.Reader) (*Message, error) {
	m := NewMessage()
	tr := &trimReader{reader: r}
	tp := textproto.NewReader(bufio.NewReader(tr))
	// 解析邮件头
	headers, err := tp.ReadMIMEHeader()
	if err != nil {
		return m, err
	}
	// 解析并设置主题、收件人、抄送、密送和发件人
	for name, values := range headers {
		switch {
		case name == "Subject":
			m.Subject = values[0]
			decodedSubject, err := (&mime.WordDecoder{}).DecodeHeader(m.Subject)
			if err == nil && len(decodedSubject) > 0 {
				m.Subject = decodedSubject
			}
			delete(headers, name)
		case name == "To":
			for _, toValues := range values {
				addresses := strings.Split(toValues, ",")
				for _, address := range addresses {
					decoded, err := (&mime.WordDecoder{}).DecodeHeader(strings.TrimSpace(address))
					if err == nil {
						m.To = append(m.To, decoded)
					} else {
						m.To = append(m.To, address)
					}
				}
			}
			delete(headers, name)
		case name == "Cc":
			for _, ccValues := range values {
				addresses := strings.Split(ccValues, ",")
				for _, cc := range addresses {
					decodedCC, err := (&mime.WordDecoder{}).DecodeHeader(strings.TrimSpace(cc))
					if err == nil {
						m.Cc = append(m.Cc, decodedCC)
					} else {
						m.Cc = append(m.Cc, cc)
					}
				}
			}
			delete(headers, name)
		case name == "Bcc":
			for _, bccValues := range values {
				addresses := strings.Split(bccValues, ",")
				for _, bcc := range addresses {
					decodedBCC, err := (&mime.WordDecoder{}).DecodeHeader(strings.TrimSpace(bcc))
					if err == nil {
						m.Bcc = append(m.Bcc, decodedBCC)
					} else {
						m.Bcc = append(m.Bcc, bcc)
					}
				}
			}
			delete(headers, name)
		case name == "From":
			m.From = values[0]
			decodedFrom, err := (&mime.WordDecoder{}).DecodeHeader(m.From)
			if err == nil && len(decodedFrom) > 0 {
				m.From = decodedFrom
			}
			delete(headers, name)
		}
	}
	m.Headers = headers
	bodyReader := tp.R
	// 递归解析 MIME 的各个部分
	parts, err := parseMIMEParts(m.Headers, bodyReader, 0)
	if err != nil {
		return m, err
	}
	for _, p := range parts {
		if contentType := p.header.Get("Content-Type"); contentType == "" {
			return m, ErrMissingContentType
		}
		contentType, _, err := mime.ParseMediaType(p.header.Get("Content-Type"))
		if err != nil {
			return m, err
		}
		// 根据是否存在值为 "attachment" 的 Content-Disposition 头判断该部分是否为附件。
		if disposition := p.header.Get("Content-Disposition"); disposition != "" {
			disposition, params, err := mime.ParseMediaType(p.header.Get("Content-Disposition"))
			if err != nil {
				return m, err
			}
			filename, hasFilename := params["filename"]
			if disposition == "attachment" || (disposition == "inline" && hasFilename) {
				_, err = m.Attach(bytes.NewReader(p.body), filename, contentType)
				if err != nil {
					return m, err
				}
				continue
			}
		}
		switch {
		case contentType == "text/plain":
			m.text = p.body
		case contentType == "text/html":
			m.html = p.body
		}
	}
	return m, nil
}

// maxMIMEDepth 限制 MIME 嵌套解析的最大深度，避免深嵌套邮件耗尽调用栈。
const maxMIMEDepth = 10

// parseMIMEParts 递归遍历 MIME 实体，返回包含所有（扁平化）mime.Part 的切片。
// depth 是当前的嵌套深度，超过 maxMIMEDepth 时返回错误。
func parseMIMEParts(header textproto.MIMEHeader, r io.Reader, depth int) ([]*part, error) {
	var parts []*part
	if depth > maxMIMEDepth {
		return parts, fmt.Errorf("mailkit: MIME nesting depth exceeds the limit %d", maxMIMEDepth)
	}
	// 未指定 Content-Type 时设置为默认值
	if _, ok := header["Content-Type"]; !ok {
		header.Set("Content-Type", defaultContentType)
	}
	contentType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		return parts, err
	}
	// 属于 multipart 邮件时递归解析各部分
	if strings.HasPrefix(contentType, "multipart/") {
		if _, ok := params["boundary"]; !ok {
			return parts, ErrMissingBoundary
		}
		multipartReader := multipart.NewReader(r, params["boundary"])
		for {
			p, err := multipartReader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return parts, err
			}
			subParts, err := parsePart(p, depth)
			if err != nil {
				return parts, err
			}
			parts = append(parts, subParts...)
		}
	} else {
		// 非 multipart 邮件时，将正文内容作为单个 "part" 解析
		if header.Get("Content-Transfer-Encoding") == "quoted-printable" {
			r = quotedprintable.NewReader(r)
		}
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, r); err != nil {
			return parts, err
		}
		parts = append(parts, &part{body: buf.Bytes(), header: header})
	}
	return parts, nil
}

// parsePart 解析 multipart 中的单个部分。
// 关闭 part 会丢弃其中未读取的内容，保证 multipart 读取器可以继续读取后续部分。
func parsePart(p *multipart.Part, depth int) ([]*part, error) {
	defer func() {
		_ = p.Close()
	}()

	if _, ok := p.Header["Content-Type"]; !ok {
		p.Header.Set("Content-Type", defaultContentType)
	}
	contentType, _, err := mime.ParseMediaType(p.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(contentType, "multipart/") {
		// 嵌套的 multipart 继续递归解析
		return parseMIMEParts(p.Header, p, depth+1)
	}
	var reader io.Reader = p
	const contentTransferEncoding = "Content-Transfer-Encoding"
	if p.Header.Get(contentTransferEncoding) == "base64" {
		reader = base64.NewDecoder(base64.StdEncoding, reader)
	}
	// 将该部分的数据拷贝到缓冲区
	var buf bytes.Buffer
	if _, err = io.Copy(&buf, reader); err != nil {
		return nil, err
	}
	return []*part{{body: buf.Bytes(), header: p.Header}}, nil
}

// Attach 用于将 io.Reader 中的内容作为附件添加到邮件中。
// 必填参数包括 io.Reader、附件文件名和 Content-Type。
// 成功时返回创建好的 Attachment 供外部引用，error 为 nil。
func (m *Message) Attach(r io.Reader, filename string, contentType string) (a *Attachment, err error) {
	var buf bytes.Buffer
	if _, err = io.Copy(&buf, r); err != nil {
		return
	}
	attachment := &Attachment{
		Filename: filename,
		Header:   textproto.MIMEHeader{},
		Content:  buf.Bytes(),
	}
	if contentType != "" {
		attachment.Header.Set("Content-Type", contentType)
	} else {
		attachment.Header.Set("Content-Type", "application/octet-stream")
	}
	attachment.Header.Set("Content-Disposition", fmt.Sprintf("attachment;\r\n filename=\"%s\"", filename))
	attachment.Header.Set("Content-ID", fmt.Sprintf("<%s>", filename))
	attachment.Header.Set("Content-Transfer-Encoding", "base64")
	m.Attachments = append(m.Attachments, attachment)
	return attachment, nil
}

// AttachFile 用于将文件内容作为附件添加到邮件中。
// 它尝试打开 filename 指向的文件，成功后创建一个 Attachment。
// 该 Attachment 随后被追加到 Message.Attachments 切片中。
// 成功时返回创建好的 Attachment 供外部引用，error 为 nil。
func (m *Message) AttachFile(filename string) (a *Attachment, err error) {
	file, err := os.Open(filename)
	if err != nil {
		return
	}
	defer func() {
		_ = file.Close()
	}()

	contentType := mime.TypeByExtension(filepath.Ext(filename))
	basename := filepath.Base(filename)
	return m.Attach(file, basename, contentType)
}

// msgHeaders 将 Message 的各个字段和自定义头以符合标准的方式合并，
// 生成用于最终邮件的 MIMEHeader。它不会修改 m.Headers。
//
// 除非 m.Headers 中已存在相应头，否则使用 m 的 To、Cc、From、Subject 字段。
// 除非在 m.Headers 中设置，否则 "Date" 会填入当前时间。
func (m *Message) msgHeaders() (textproto.MIMEHeader, error) {
	header := make(textproto.MIMEHeader, len(m.Headers)+6)
	if m.Headers != nil {
		for _, name := range []string{"Reply-To", "To", "Cc", "From", "Subject", "Date", "Message-Id", "MIME-Version"} {
			if value, ok := m.Headers[name]; ok {
				header[name] = value
			}
		}
	}
	// 有对应取值时设置请求头。
	if _, ok := header["Reply-To"]; !ok && len(m.ReplyTo) > 0 {
		header.Set("Reply-To", strings.Join(m.ReplyTo, ", "))
	}
	if _, ok := header["To"]; !ok && len(m.To) > 0 {
		header.Set("To", strings.Join(m.To, ", "))
	}
	if _, ok := header["Cc"]; !ok && len(m.Cc) > 0 {
		header.Set("Cc", strings.Join(m.Cc, ", "))
	}
	if _, ok := header["Subject"]; !ok && m.Subject != "" {
		header.Set("Subject", m.Subject)
	}
	// 回执请求：RFC 3798 使用 Disposition-Notification-To，
	// 多数客户端同时识别 Read-Receipt，两个头都带上以兼容不同客户端。
	if len(m.ReadReceipt) > 0 {
		receipt := strings.Join(m.ReadReceipt, ", ")
		if _, ok := header["Read-Receipt"]; !ok {
			header.Set("Read-Receipt", receipt)
		}
		if _, ok := header["Disposition-Notification-To"]; !ok {
			header.Set("Disposition-Notification-To", receipt)
		}
	}
	if _, ok := header["Message-Id"]; !ok {
		messageID, err := generateMessageID()
		if err != nil {
			return nil, err
		}
		header.Set("Message-Id", messageID)
	}
	// Date 和 From 是必需的头。
	if _, ok := header["From"]; !ok {
		header.Set("From", m.From)
	}
	if _, ok := header["Date"]; !ok {
		header.Set("Date", time.Now().Format(time.RFC1123Z))
	}
	if _, ok := header["MIME-Version"]; !ok {
		header.Set("MIME-Version", "1.0")
	}
	for field, values := range m.Headers {
		if _, ok := header[field]; !ok {
			header[field] = values
		}
	}
	return header, nil
}

func writeMessage(out io.Writer, data []byte, mediaType string, partWriter *multipart.Writer) error {
	if partWriter != nil {
		header := textproto.MIMEHeader{
			"Content-Type":              {mediaType + "; charset=UTF-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		}
		if _, err := partWriter.CreatePart(header); err != nil {
			return err
		}
	}

	quotedWriter := quotedprintable.NewWriter(out)
	// 写入文本内容
	if _, err := quotedWriter.Write(data); err != nil {
		_ = quotedWriter.Close()
		return err
	}
	return quotedWriter.Close()
}

func (m *Message) categorizeAttachments() (htmlRelated, others []*Attachment) {
	for _, attachment := range m.Attachments {
		if attachment.HTMLRelated {
			htmlRelated = append(htmlRelated, attachment)
		} else {
			others = append(others, attachment)
		}
	}
	return
}

// Bytes 将 Message 对象转换为 []byte 形式，包含所有必要的 MIMEHeaders、边界等信息。
func (m *Message) Bytes() (data []byte, err error) {
	buf := bytes.NewBuffer(make([]byte, 0, 4096))

	headers, err := m.msgHeaders()
	if err != nil {
		return nil, err
	}

	htmlAttachments, otherAttachments := m.categorizeAttachments()
	if len(m.html) == 0 && len(htmlAttachments) > 0 {
		return nil, errors.New("mailkit: there are html attachments, but no html body")
	}

	var (
		isMixed       = len(otherAttachments) > 0
		isAlternative = len(m.text) > 0 && len(m.html) > 0
		isRelated     = len(htmlAttachments) > 0
	)

	// MIME 结构：
	//   有普通附件：顶层是 multipart/mixed，正文作为它的第一个部分；
	//   无普通附件：正文自身作为顶层，可能是 multipart/alternative、
	//   multipart/related，也可能只是一个部分。
	// bodyContainer 是承载正文部分的容器，为 nil 表示正文只是一个部分。
	var topWriter *multipart.Writer
	var bodyContainer *multipart.Writer
	var alternativeWriter *multipart.Writer
	var relatedWriter *multipart.Writer
	// bodyIsRelated 表示 bodyContainer 就是承载 HTML 内嵌附件的 related 容器。
	bodyIsRelated := false

	// 出错返回时，把已经创建但还没关闭的 multipart 写器按创建顺序的逆序关闭，
	// 避免遗留未收尾的 MIME 结构。
	defer func() {
		if err == nil {
			return
		}
		if relatedWriter != nil {
			_ = relatedWriter.Close()
		}
		if alternativeWriter != nil {
			_ = alternativeWriter.Close()
		}
		if topWriter != nil {
			_ = topWriter.Close()
		}
	}()

	switch {
	case isMixed:
		topWriter = multipart.NewWriter(buf)
		headers.Set("Content-Type", "multipart/mixed;\r\n boundary="+topWriter.Boundary())
	case isAlternative:
		topWriter = multipart.NewWriter(buf)
		headers.Set("Content-Type", "multipart/alternative;\r\n boundary="+topWriter.Boundary())
		bodyContainer = topWriter
	case isRelated:
		topWriter = multipart.NewWriter(buf)
		headers.Set("Content-Type", "multipart/related;\r\n boundary="+topWriter.Boundary())
		bodyContainer = topWriter
		bodyIsRelated = true
	case len(m.html) > 0:
		headers.Set("Content-Type", "text/html; charset=UTF-8")
		headers.Set("Content-Transfer-Encoding", "quoted-printable")
	default:
		headers.Set("Content-Type", "text/plain; charset=UTF-8")
		headers.Set("Content-Transfer-Encoding", "quoted-printable")
	}
	headerToBytes(buf, headers)
	_, err = io.WriteString(buf, "\r\n")
	if err != nil {
		return nil, err
	}

	// mixed 场景下，正文需要先包装成 mixed 的第一个部分。
	if isMixed && isAlternative {
		alternativeWriter = multipart.NewWriter(buf)
		header := textproto.MIMEHeader{
			"Content-Type": {"multipart/alternative;\r\n boundary=" + alternativeWriter.Boundary()},
		}
		if _, err = topWriter.CreatePart(header); err != nil {
			return nil, err
		}
		bodyContainer = alternativeWriter
	}
	// bodyWriter 是承载正文部分的写入器：
	//   - 正文是 multipart 容器时就是 bodyContainer；
	//   - mixed 场景下正文只是 mixed 的第一个部分，写入 topWriter；
	//   - 其余情况为 nil，正文直接写入 buf。
	bodyWriter := bodyContainer
	if bodyWriter == nil {
		bodyWriter = topWriter
	}
	if len(m.text) > 0 {
		// 写入文本内容
		if err = writeMessage(buf, m.text, "text/plain", bodyWriter); err != nil {
			return nil, err
		}
	}
	if len(m.html) > 0 {
		// HTML 带内嵌附件时，HTML 和内嵌附件需要放在同一个 multipart/related 容器里。
		htmlWriter := bodyWriter
		if isRelated && !bodyIsRelated {
			if bodyWriter == nil {
				return nil, errors.New("mailkit: body writer is nil")
			}
			relatedWriter = multipart.NewWriter(buf)
			header := textproto.MIMEHeader{
				"Content-Type": {"multipart/related;\r\n boundary=" + relatedWriter.Boundary()},
			}
			if _, err = bodyWriter.CreatePart(header); err != nil {
				return nil, err
			}
			htmlWriter = relatedWriter
		}
		// 写入 HTML 内容
		if err = writeMessage(buf, m.html, "text/html", htmlWriter); err != nil {
			return nil, err
		}
		if isRelated {
			for _, attachment := range htmlAttachments {
				partWriter, err := htmlWriter.CreatePart(attachment.Header)
				if err != nil {
					return nil, err
				}
				// 将 base64 封装后的内容写入该部分
				if err = base64Wrap(partWriter, attachment.Content); err != nil {
					return nil, err
				}
			}
			if relatedWriter != nil {
				// related 容器的结束边界必须紧跟在它的内容之后。
				if err = relatedWriter.Close(); err != nil {
					return nil, err
				}
				relatedWriter = nil
			}
		}
	}
	if alternativeWriter != nil {
		// alternative 容器的结束边界必须早于后续的附件部分。
		if err = alternativeWriter.Close(); err != nil {
			return nil, err
		}
		alternativeWriter = nil
	}
	// 如有需要则创建附件部分
	for _, attachment := range otherAttachments {
		partWriter, err := topWriter.CreatePart(attachment.Header)
		if err != nil {
			return nil, err
		}
		// 将 base64 封装后的内容写入该部分
		if err = base64Wrap(partWriter, attachment.Content); err != nil {
			return nil, err
		}
	}
	if topWriter != nil {
		if err = topWriter.Close(); err != nil {
			return nil, err
		}
		topWriter = nil
	}
	return buf.Bytes(), nil
}

// 选择并解析 SMTP 信封发件人地址。优先使用 Message.Sender，未设置时回退到 Message.From。
func (m *Message) parseSender() (string, error) {
	if m.Sender != "" {
		sender, err := mail.ParseAddress(m.Sender)
		if err != nil {
			return "", err
		}
		return sender.Address, nil
	}
	from, err := mail.ParseAddress(m.From)
	if err != nil {
		return "", err
	}
	return from.Address, nil
}

// Attachment 是表示邮件附件的结构体。
// 基于 mime/multipart.FileHeader 结构体，Attachment 包含附件的名称、MIMEHeader 和内容
type Attachment struct {
	Filename    string
	Header      textproto.MIMEHeader
	Content     []byte
	HTMLRelated bool
}

// base64Wrap 对附件内容进行 base64 编码，并按 RFC 2045 标准折行（每行 76 个字符）
// 编码结果随后写入指定的 io.Writer
func base64Wrap(dst io.Writer, data []byte) error {
	// 每行 76 个 base64 字符对应 57 个原始字节。
	const maxRawBytes = 57
	// 每行的缓冲区，包含行尾的 CRLF。
	line := make([]byte, maxLineLength+len("\r\n"))
	copy(line[maxLineLength:], "\r\n")
	// 持续处理原始数据块，直到剩余数据不足以填满一行。
	for len(data) >= maxRawBytes {
		base64.StdEncoding.Encode(line, data[:maxRawBytes])
		if _, err := dst.Write(line); err != nil {
			return err
		}
		data = data[maxRawBytes:]
	}
	// 处理最后一块不足一行的数据。
	if len(data) > 0 {
		encoded := line[:base64.StdEncoding.EncodedLen(len(data))]
		base64.StdEncoding.Encode(encoded, data)
		encoded = append(encoded, "\r\n"...)
		if _, err := dst.Write(encoded); err != nil {
			return err
		}
	}
	return nil
}

// headerToBytes 将 "header" 渲染到 "buff"。如果某个字段有多个值，
// 则会输出多行 "Field: value\r\n"。
func headerToBytes(dst io.Writer, header textproto.MIMEHeader) {
	for field, values := range header {
		for _, value := range values {
			// bytes.Buffer.Write() 永远不会返回错误。
			_, _ = io.WriteString(dst, field)
			_, _ = io.WriteString(dst, ": ")
			// 需要时对头字段编码后写入
			switch {
			case field == "Content-Type" || field == "Content-Disposition":
				_, _ = dst.Write([]byte(value))
			case field == "From" || field == "To" || field == "Cc" || field == "Bcc":
				participants := strings.Split(value, ",")
				for i, participant := range participants {
					addr, err := mail.ParseAddress(participant)
					if err != nil {
						continue
					}
					if addr.Name != "" {
						participants[i] = fmt.Sprintf("%s <%s>", mime.QEncoding.Encode("UTF-8", addr.Name), addr.Address)
					}
				}
				_, _ = dst.Write([]byte(strings.Join(participants, ", ")))
			default:
				_, _ = dst.Write([]byte(mime.QEncoding.Encode("UTF-8", value)))
			}
			_, _ = io.WriteString(dst, "\r\n")
		}
	}
}

var maxBigInt = big.NewInt(math.MaxInt64)

// generateMessageID 生成并返回一个符合 RFC 2822 的 Message-ID 字符串，例如：
// <1444789264909237300.3464.1819418242800517193@DESKTOP01>
//
// Message-ID 由以下参数生成：
// - 距离 Epoch 纪元的纳秒数
// - 调用方的进程 PID
// - 一个密码学随机的 int64
// - 发送方主机名
func generateMessageID() (string, error) {
	now := time.Now().UnixNano()
	pid := os.Getpid()
	randomInt, err := rand.Int(rand.Reader, maxBigInt)
	if err != nil {
		return "", err
	}
	hostname, err := os.Hostname()
	// 获取主机名失败时回退使用 localhost
	if err != nil {
		hostname = "localhost.localdomain"
	}
	msgID := fmt.Sprintf("<%d.%d.%d@%s>", now, pid, randomInt, hostname)
	return msgID, nil
}
