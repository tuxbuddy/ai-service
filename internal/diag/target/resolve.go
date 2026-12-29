// Package target binds a diagnostic request to one visible Manage instance.
package target

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

type Agent struct {
	ID        uint64 `json:"id"`
	IP        string `json:"ip"`
	Hostname  string `json:"hostname"`
	ProjectID uint64 `json:"project_id"`
}

func address(ip string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, errors.New("诊断目标需要有效的 IPv4 或 IPv6 地址")
	}
	return addr.Unmap(), nil
}

// SameAddress compares instance addresses using the same rules as Lookup.
func SameAddress(a, b string) bool {
	x, err := address(a)
	if err != nil {
		return false
	}
	y, err := address(b)
	return err == nil && x == y
}

// Lookup requests strict matching. Old versions ignore exact_ip and return
// up to twenty fuzzy matches. Never infer uniqueness from a full legacy page.
func Lookup(ip string, get func(string) (json.RawMessage, error)) (*Agent, error) {
	want, err := address(ip)
	if err != nil {
		return nil, err
	}
	data, err := get("api/v1/instances/quick-search?exact_ip=true&keyword=" + url.QueryEscape(strings.TrimSpace(ip)))
	if err != nil {
		return nil, err
	}
	var response struct {
		List      json.RawMessage `json:"list"`
		Match     json.RawMessage `json:"match"`
		Exact     json.RawMessage `json:"exact_ip"`
		Ambiguous json.RawMessage `json:"ambiguous"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("quick-search: 解析响应失败: %w", err)
	}
	var candidates []Agent
	if response.Exact != nil || response.Ambiguous != nil || response.Match != nil {
		if string(response.Exact) != "true" || string(response.Ambiguous) != "false" || response.List != nil {
			return nil, errors.New("当前地址无法唯一定位实例，请核对项目与实例编号")
		}
		if response.Match != nil {
			var match Agent
			if err := json.Unmarshal(response.Match, &match); err != nil {
				return nil, fmt.Errorf("quick-search: 解析匹配结果失败: %w", err)
			}
			candidates = []Agent{match}
		}
	} else {
		if err := json.Unmarshal(response.List, &candidates); err != nil {
			return nil, fmt.Errorf("quick-search: 解析候选列表失败: %w", err)
		}
		if len(candidates) >= 20 {
			return nil, errors.New("旧版实例搜索结果可能不完整，请指定实例编号或升级 Manage 后按 IP 查询")
		}
	}
	var found *Agent
	for i := range candidates {
		row := &candidates[i]
		current, err := address(row.IP)
		if err != nil || current != want {
			continue
		}
		if found != nil {
			return nil, errors.New("多个实例使用相同 IP，请核对项目与实例编号")
		}
		if row.ID == 0 || row.ProjectID == 0 {
			return nil, errors.New("实例尚未归属项目或缺少实例编号，无法定位诊断对象")
		}
		found = row
	}
	if found == nil {
		return nil, fmt.Errorf("未在管控面找到 IP %s 对应的实例", want)
	}
	return found, nil
}
