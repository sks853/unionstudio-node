package plugin

import (
	"encoding/json"
	"strings"
)

// credentialMarks 是判据里的凭据关键字，与协议中日志打码的字段名清单一致。
// 命中即视为凭据：界面上只显示末四位，落盘时值也要打码。
var credentialMarks = []string{
	"token", "key", "apikey", "secret", "password", "passwd", "credential", "auth",
}

// CredentialKey 判断某个参数名是否属于凭据类字段。
func CredentialKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return false
	}
	for _, m := range credentialMarks {
		if strings.Contains(k, m) {
			return true
		}
	}
	return false
}

// MaskSecret 把凭据值打成 *** 加末四位。
// 太短的值连末四位都不给，免得等于把原文说出来。
func MaskSecret(v string) string {
	if v == "" {
		return ""
	}
	r := []rune(v)
	if len(r) <= 4 {
		return "***"
	}
	return "***" + string(r[len(r)-4:])
}

// IsMasked 判断一个值是不是 MaskSecret 的产物。
// 界面把打码值原样回传表示「沿用原值」，落盘前要能认出来。
func IsMasked(v string) bool {
	return strings.HasPrefix(v, "***")
}

// ConfigEnv 把参数摊成进程的环境变量：每个配置项一份 HUB_CFG_<KEY>，
// 另给一份整包 JSON 的 HUB_CONFIG，token 项再多给一份 HUB_TOKEN。
// 只输出清单声明过的键，配置里遗留的其它键不往外泄。
func ConfigEnv(fields []Field, values map[string]string) []string {
	all := make(map[string]string, len(fields))
	env := make([]string, 0, len(fields)+2)
	for _, f := range fields {
		v := values[f.Key]
		all[f.Key] = v
		env = append(env, "HUB_CFG_"+strings.ToUpper(f.Key)+"="+v)
	}
	if raw, err := json.Marshal(all); err == nil {
		env = append(env, "HUB_CONFIG="+string(raw))
	}
	if _, ok := all["token"]; ok {
		env = append(env, "HUB_TOKEN="+all["token"])
	}
	return env
}

// mergeValues 把一次提交的参数合并进已存值。
// 空值或原样回传的打码值表示沿用，这是界面上「不回显密钥」的配套约定。
func mergeValues(fields []Field, cur, in map[string]string) (map[string]string, bool) {
	out := make(map[string]string, len(cur))
	for k, v := range cur {
		out[k] = v
	}
	changed := false
	for _, f := range fields {
		v, ok := in[f.Key]
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if f.Credential() && IsMasked(v) {
			continue
		}
		if out[f.Key] != v {
			out[f.Key] = v
			changed = true
		}
	}
	return out, changed
}
