package conf

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// remoteSensitiveYAMLPaths 是远程文档不允许出现的敏感 yaml 路径（与
// remoteSensitivePaths 的判据一一对应）。覆盖测试构造远程文档时要跳过它们。
var remoteSensitiveYAMLPaths = map[string]bool{
	"auth.jwt_secret":              true,
	"auth.pass_sign_secret":        true,
	"database.password":            true,
	"redis.password":               true,
	"llm.api_key":                  true,
	"llm.extra_yaml":               true,
	"embedding.api_key":            true,
	"integration.manager_token":    true,
	"integration.diag_auth_token":  true,
	"integration.diag_auth_header": true,
	"diag.auth_header":             true,
}

// 覆盖钉子：fileConfig 的每个非敏感叶子都必须有远程映射。新增 fileConfig
// 字段却忘了在 remote.go 的 overlayRemote 里接线时，本测试即红。
func TestRemoteOverlayCoversEveryNonSensitiveField(t *testing.T) {
	leaves := map[string]any{}
	collectFileConfigLeaves(reflect.TypeOf(fileConfig{}), "", leaves)
	if len(leaves) == 0 {
		t.Fatal("fileConfig 叶子枚举为空")
	}

	doc := map[string]any{}
	for path, val := range leaves {
		if remoteSensitiveYAMLPaths[path] {
			continue
		}
		setYAMLPath(doc, path, val)
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	rc, err := ParseRemoteConfig(data)
	if err != nil {
		t.Fatalf("ParseRemoteConfig(全字段远程文档): %v", err)
	}

	cfg := &Config{}
	applied := ApplyStartup(cfg, rc)
	got := map[string]bool{}
	for _, p := range applied {
		got[p] = true
	}

	for path := range leaves {
		if remoteSensitiveYAMLPaths[path] {
			continue
		}
		want := path
		if strings.HasPrefix(path, "permgate.rules.") {
			want = "permgate.rules" // 三档规则集整体应用的同一路径
		}
		if !got[want] {
			t.Errorf("远程字段 %s 未被 ApplyStartup 应用（overlayRemote 缺映射）", path)
		}
	}

	// 敏感路径必须被 ParseRemoteConfig 整份拒载（fail-loud）。
	for path := range remoteSensitiveYAMLPaths {
		val, ok := leaves[path]
		if !ok {
			t.Errorf("声称敏感的路径 %s 不是 fileConfig 叶子", path)
			continue
		}
		doc := map[string]any{}
		setYAMLPath(doc, path, val)
		data, err := yaml.Marshal(doc)
		if err == nil {
			_, err = ParseRemoteConfig(data)
		}
		if err == nil {
			t.Errorf("敏感路径 %s 未被 ParseRemoteConfig 拒载", path)
		}
	}
}

func collectFileConfigLeaves(t reflect.Type, prefix string, out map[string]any) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("yaml")
		if tag == "" || tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch ft.Kind() {
		case reflect.Struct:
			collectFileConfigLeaves(ft, path, out)
		case reflect.Slice:
			if ft.Elem().Kind() == reflect.Struct {
				out[path] = []map[string]any{{"tool": "probe-tool", "content": "v:" + path}}
			} else {
				out[path] = []string{"v:" + path}
			}
		case reflect.String:
			out[path] = "v:" + path
		case reflect.Int, reflect.Int64:
			out[path] = 7
		case reflect.Float64:
			out[path] = 0.5
		case reflect.Bool:
			out[path] = true
		default:
			panic("collectFileConfigLeaves: unsupported kind " + ft.Kind().String() + " at " + path)
		}
	}
}

func setYAMLPath(doc map[string]any, path string, val any) {
	parts := strings.Split(path, ".")
	cur := doc
	for _, p := range parts[:len(parts)-1] {
		next, ok := cur[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[p] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = val
}
