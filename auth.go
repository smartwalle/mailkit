package mailkit

import (
	"fmt"
	"net/smtp"
	"strings"
)

type loginAuth struct {
	username, password string
}

// LoginAuth 返回一个使用 LOGIN 机制进行认证的 smtp.Auth 实现。
func LoginAuth(username, password string) smtp.Auth {
	return &loginAuth{username, password}
}

// Start 返回认证方式名称，不携带初始响应，由服务端先发起用户名、密码的询问。
func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", nil, nil
}

// Next 根据服务端的挑战内容返回用户名或密码。
// 不同服务端的提示文本不完全一致，这里按前缀做大小写不敏感的匹配。
func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	challenge := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.HasPrefix(challenge, "username"), strings.HasPrefix(challenge, "user name"):
		return []byte(a.username), nil
	case strings.HasPrefix(challenge, "password"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("mailkit: unexpected server challenge: %s", fromServer)
	}
}
