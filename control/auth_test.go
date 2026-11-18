package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// KeyMatches 是口令比较的唯一口径，别再在别处写 `==`。
//
// 背景：浏览器 <video>/HLS 只能靠 Cookie `jsk` 带密钥，前端写 cookie 必须
// encodeURIComponent；cookie 值不会被服务端自动解码，所以口令含中文/空格/百分号时，
// 播放链路会一直 401，而走 X-Access-Key 头的 API 正常。
func TestKeyMatches(t *testing.T) {
	cases := []struct {
		name string
		sent string
		want string
		ok   bool
	}{
		{"未启用防护（want 为空）", "任意", "", true},
		{"完全一致", "jetool", "jetool", true},
		{"没带密钥", "", "jetool", false},
		{"不一致", "jetoo1", "jetool", false},
		{"cookie 里的中文口令被 URL 编码", "%E5%8F%A3%E4%BB%A4", "口令", true},
		{"cookie 里的空格被编码成 +", "a+b", "a b", true},
		{"cookie 里的空格被编码成 %20", "a%20b", "a b", true},
		{"口令本身含百分号（原文匹配优先，不会被误解码）", "a%20b", "a%20b", true},
		{"编码过的口令仍不等于别的口令", "%E5%8F%A3%E4%BB%A4", "口令2", false},
		{"非法的百分号转义按原文处理", "a%zz", "a%zz", true},
		{"非法的百分号转义不匹配别的口令", "a%zz", "b", false},
	}
	for _, c := range cases {
		if got := keyMatches(c.sent, c.want); got != c.ok {
			t.Errorf("%s: keyMatches(%q, %q) = %v, 期望 %v", c.name, c.sent, c.want, got, c.ok)
		}
	}
}

// 密钥载体优先级：唯一口令头 > MCP 身份头 > Bearer > ?key= > Cookie jsk。
func TestAccessKeyOfPrecedence(t *testing.T) {
	newReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/streams?key=fromQuery", nil)
		r.AddCookie(&http.Cookie{Name: "jsk", Value: "fromCookie"})
		return r
	}

	r := newReq()
	if got := accessKeyOf(r); got != "fromQuery" {
		t.Errorf("没带头时应回退 ?key=，得到 %q", got)
	}

	r = newReq()
	r.Header.Set("Authorization", "Bearer fromBearer")
	if got := accessKeyOf(r); got != "fromBearer" {
		t.Errorf("Bearer 应优先于 ?key=，得到 %q", got)
	}

	r = newReq()
	r.Header.Set("Authorization", "Bearer fromBearer")
	r.Header.Set("X-Access-Key", "fromHeader")
	if got := accessKeyOf(r); got != "fromHeader" {
		t.Errorf("X-Access-Key 应最优先，得到 %q", got)
	}

	// 只有 cookie（<video>/HLS 的真实情况）
	r = httptest.NewRequest(http.MethodGet, "/live/cam1.flv", nil)
	r.AddCookie(&http.Cookie{Name: "jsk", Value: "%E5%8F%A3%E4%BB%A4"})
	if got := accessKeyOf(r); got != "%E5%8F%A3%E4%BB%A4" {
		t.Errorf("应原样返回 cookie 值交给 keyMatches 解码，得到 %q", got)
	}
	if !keyMatches(accessKeyOf(r), "口令") {
		t.Error("编码后的 cookie 值应能匹配中文口令")
	}
}

// getenv 里的 configToken 不能当访问口令用：/jetdesk/config 的 Authorization 是公开常量。
func TestConfigAccessKeyOfIgnoresBearer(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/jetdesk/config", nil)
	r.Header.Set("Authorization", "Bearer jetool")
	r.AddCookie(&http.Cookie{Name: "jsk", Value: "jetool"})
	if got := configAccessKeyOf(r); got != "" {
		t.Errorf("configAccessKeyOf 不应识别 Authorization / cookie，得到 %q", got)
	}
	r.Header.Set("X-Access-Key", "real-key")
	if got := configAccessKeyOf(r); got != "real-key" {
		t.Errorf("应只认 X-Access-Key，得到 %q", got)
	}
}
