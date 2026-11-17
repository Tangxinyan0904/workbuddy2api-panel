package panel

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 皮肤样式表的接线：免鉴权能取到（页面本身免鉴权，样式跟着页面走，否则登录前
// 就是一张没换皮的页）、带安全响应头、CSP 放行同源样式。
func TestSkinStylesheetServed(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/skin.css", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("skin.css code=%d want 200（不带密钥也要能取到）", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		// 响应头带了 nosniff，类型不对浏览器会直接拒绝应用这张样式表。
		t.Errorf("skin.css Content-Type=%q want text/css", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "style-src 'self'") {
		t.Errorf("CSP 未放行同源样式表: %q", csp)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("skin.css 缺少 X-Content-Type-Options: nosniff")
	}
	body := rec.Body.String()
	if open, shut := strings.Count(body, "{"), strings.Count(body, "}"); open == 0 || open != shut {
		// 少一个花括号，浏览器会把后面的规则整段吞掉，而且不报错。
		t.Errorf("skin.css 花括号不配对: { %d 个, } %d 个", open, shut)
	}
	// CSP 只放行同源样式和 data: 图片（font-src 落到 default-src 'none'）。皮肤里写了
	// @import 或外链 url()，浏览器会静默拦掉那一条：某个图标或字体就是不出来，页面上
	// 没有任何报错。
	if strings.Contains(body, "@import") {
		t.Error("skin.css 不能用 @import（会被 CSP 拦掉）")
	}
	for rest := body; ; {
		i := strings.Index(rest, "url(")
		if i < 0 {
			break
		}
		rest = rest[i+len("url("):]
		if !strings.HasPrefix(rest, `"data:`) {
			t.Errorf("skin.css 里的 url() 只能是 data: 内联资源，发现 %q", rest[:min(40, len(rest))])
		}
	}
}

// 皮肤靠「同优先级、靠后者胜」覆盖内联样式表，所以 <link> 必须排在 </style> 之后；
// 挪到前面不会报任何错，只是整张皮肤悄悄失效。URL 上的指纹与内容绑定，理由同
// TestScriptURLsCarryContentFingerprint：新页面配到旧样式就是半新半旧的界面。
func TestSkinLinkedAfterInlineStyles(t *testing.T) {
	p := newTestPanel()
	page := httptest.NewRecorder()
	p.ServeHTTP(page, httptest.NewRequest("GET", "/panel/", nil))
	body := page.Body.String()

	const ref = `<link rel="stylesheet" href="skin.css?v=`
	iLink := strings.Index(body, ref)
	if iLink < 0 {
		t.Fatal("index.html 未引用带指纹的 skin.css")
	}
	iStyleEnd := strings.Index(body, "</style>")
	if iStyleEnd < 0 || iLink < iStyleEnd {
		t.Errorf("skin.css 必须排在内联样式表之后: link@%d </style>@%d", iLink, iStyleEnd)
	}
	if iHeadEnd := strings.Index(body, "</head>"); iLink > iHeadEnd {
		t.Errorf("skin.css 应在 <head> 内加载，避免正文先按旧样式画一帧: link@%d </head>@%d", iLink, iHeadEnd)
	}

	rest := body[iLink+len(ref):]
	j := strings.IndexByte(rest, '"')
	if j < 8 {
		t.Fatalf("skin.css 指纹形态异常: %q", rest[:min(j, len(rest))])
	}
	skin := httptest.NewRecorder()
	p.ServeHTTP(skin, httptest.NewRequest("GET", "/panel/skin.css", nil))
	sum := sha256.Sum256(skin.Body.Bytes())
	if got, want := rest[:j], hex.EncodeToString(sum[:8]); got != want {
		t.Errorf("skin.css URL 指纹=%s 内容实算=%s（两者必须一致）", got, want)
	}
}
