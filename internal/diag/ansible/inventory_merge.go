package ansible

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// HostSSH 单台主机对全局 ansible 配置的覆盖（未填字段沿用全局 DispatchConfig）。
// Password 会写入 inventory 的 ansible_ssh_pass；控制机需安装 sshpass 方可非交互密码登录。
type HostSSH struct {
	User         string
	Port         int
	PrivateKey   string
	Password     string
	SSHExtraArgs string
	Become       *bool
}

// BuildInventoryHostLine 生成一行 INI inventory（inventory 别名与 ansible_host 均使用 hostKey，一般为请求里的 IP）。
func BuildInventoryHostLine(hostKey string, base *DispatchConfig, ov *HostSSH) (string, error) {
	if base == nil {
		return "", errors.New("ansible 全局配置为空")
	}
	user := base.User
	port := base.Port
	key := base.PrivateKeyFile
	sshExtra := base.SSHCommonArgs
	become := base.Become
	password := ""
	if ov != nil {
		if ov.User != "" {
			user = ov.User
		}
		if ov.Port > 0 {
			port = ov.Port
		}
		if ov.PrivateKey != "" {
			key = ov.PrivateKey
		}
		if ov.SSHExtraArgs != "" {
			if sshExtra != "" {
				sshExtra = sshExtra + " " + ov.SSHExtraArgs
			} else {
				sshExtra = ov.SSHExtraArgs
			}
		}
		if ov.Become != nil {
			become = *ov.Become
		}
		password = ov.Password
	}
	if strings.TrimSpace(user) == "" {
		return "", fmt.Errorf("主机 %q 未配置 SSH 用户：请在 ansible.user 或 ansible.per_host 下为该 IP 配置 user", hostKey)
	}
	if port <= 0 || port > 65535 {
		return "", fmt.Errorf("主机 %q SSH 端口无效: %d", hostKey, port)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s ansible_host=%s ansible_port=%d ansible_user=%s",
		hostKey, hostKey, port, quoteIniValue(user))
	if key != "" {
		k := filepath.ToSlash(key)
		fmt.Fprintf(&b, " ansible_ssh_private_key_file=%s", quoteIniValue(k))
	}
	if password != "" {
		fmt.Fprintf(&b, " ansible_ssh_pass=%s", quoteIniValue(password))
	}
	if sshExtra != "" {
		fmt.Fprintf(&b, " ansible_ssh_common_args=%s", quoteIniValue(sshExtra))
	}
	if become {
		b.WriteString(" ansible_become=yes ansible_become_method=sudo")
	}
	return b.String(), nil
}
