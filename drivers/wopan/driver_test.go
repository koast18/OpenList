package wopandriver

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	wopansdk "github.com/OpenListTeam/wopan-sdk-go"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// woPanMock mimics the WoPan dispatcher: it answers with the documented
// envelope and rejects requests whose User-Agent is not a browser UA, exactly
// like the edge does when the driver forgets wopansdk.DefaultUA.
type woPanMock struct {
	calls     []string
	refreshed int
	badUA     int
	smsSent   int
	// files maps a parent directory id to the entries QueryAllFiles returns, so a
	// test can assert that a lookup only asks for one small page.
	files map[string][]map[string]any
	// listCalls records the pageSize of every QueryAllFiles call.
	listCalls []int
	// accessToken is the token the mock decrypts params with.
	accessToken string
	// smsGate makes AppLoginAccount answer {"needSmsCode":"1"} with no token,
	// which is what an account that cannot log in with a password alone gets.
	smsGate bool
	// rejectRefreshes is how many AppRefreshToken calls answer "login failed"
	// (RSP_CODE 8005) before one succeeds, which is how a wrong client
	// identity looks from the outside.
	rejectRefreshes int
}

func (m *woPanMock) transport(t *testing.T) http.RoundTripper {
	t.Helper()
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if ua := r.Header.Get("User-Agent"); ua != wopansdk.DefaultUA {
			m.badUA++
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Body:       io.NopCloser(strings.NewReader("forbidden")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}

		// sendMessageCodeBase is not a dispatcher call: it is a plain POST with
		// {func, clientId, param} and no header envelope.
		if strings.HasSuffix(r.URL.Path, "/api-user/sendMessageCodeBase") {
			m.smsSent++
			m.calls = append(m.calls, wopansdk.KeyAppSendMessageCode)
			body := `{"STATUS":"200","MSG":"","RSP":{"RSP_CODE":"0000","RSP_DESC":"","DATA":null}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Request:    r,
			}, nil
		}

		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		var req struct {
			Header struct {
				Key string `json:"key"`
			} `json:"header"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		m.calls = append(m.calls, req.Header.Key)

		rspCode, rspDesc, data := "0000", "", "{}"
		switch req.Header.Key {
		case wopansdk.KeyAppRefreshToken:
			m.refreshed++
			if m.refreshed <= m.rejectRefreshes {
				rspCode, rspDesc = "8005", "登录失败"
				data = "null"
			} else {
				data = `{"access_token":"fedcba9876543210","refresh_token":"new-refresh"}`
			}
		case wopansdk.KeyAppLoginAccount:
			if m.smsGate {
				data = `{"needSmsCode":"1"}`
			} else {
				data = `{"access_token":"login-access-token","refresh_token":"login-refresh","phone":"13800000000"}`
			}
		case wopansdk.KeyAppQueryUser:
			data = `{"userId":"test-user"}`
		case wopansdk.KeyClassifyRule:
			data = `{"fileTypes":{}}`
		case wopansdk.KeyGetZoneInfo:
			data = `{"url":"https://example.invalid"}`
		case wopansdk.KeyFamilyUserCurrentEncode:
			data = `{"defaultHomeId":42}`
		case wopansdk.KeyQueryAllFiles:
			data = m.filesResponse(t, raw)
		}
		body := `{"STATUS":"200","RSP":{"RSP_CODE":"` + rspCode + `","RSP_DESC":"` + rspDesc + `","DATA":` + data + `}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})
}

// newTestClient mirrors Wopan.Init, but injects a mock transport and a token
// callback that does not touch the database.
func newTestClient(d *Wopan, rt http.RoundTripper) {
	d.client = wopansdk.DefaultWithRefreshToken(d.RefreshToken)
	d.client.SetAccessToken(d.AccessToken)
	d.client.SetPhone(d.Phone)
	d.client.SetHttpClient(&http.Client{Transport: rt})
	// The edge answers 403 without a browser UA, and the mock enforces it, so the
	// test client must be set up exactly like Init does.
	d.client.SetUserAgent(wopansdk.DefaultUA)
	d.client.OnRefreshToken(d.setTokens)
	d.applyClientCredentials(d.preferredClientMark())
}

func TestInitClientCredentials(t *testing.T) {
	const validAccessToken = "0123456789abcdef"

	tests := []struct {
		name            string
		accessToken     string
		refreshToken    string
		wantRefresh     bool
		wantErr         bool
		wantAccessToken string
		wantFamilyID    string
		wantMark        string
	}{
		{
			name:            "refresh only",
			refreshToken:    "refresh",
			wantRefresh:     true,
			wantAccessToken: "fedcba9876543210",
			wantFamilyID:    "42",
			wantMark:        "pc_web",
		},
		{
			name:            "short access token with refresh",
			accessToken:     "short",
			refreshToken:    "refresh",
			wantRefresh:     true,
			wantAccessToken: "fedcba9876543210",
			wantFamilyID:    "42",
			wantMark:        "pc_web",
		},
		{
			name:            "both tokens",
			accessToken:     validAccessToken,
			refreshToken:    "refresh",
			wantAccessToken: validAccessToken,
			wantFamilyID:    "42",
			wantMark:        "pc_web",
		},
		{
			name:            "access token only",
			accessToken:     validAccessToken,
			wantAccessToken: validAccessToken,
			wantFamilyID:    "42",
			wantMark:        "pc_web",
		},
		{
			name:    "no credentials",
			wantErr: true,
		},
		{
			name:        "short access token without refresh",
			accessToken: "short",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &woPanMock{}
			d := &Wopan{Addition: Addition{
				AccessToken:  tt.accessToken,
				RefreshToken: tt.refreshToken,
			}}
			newTestClient(d, mock.transport(t))

			err := d.initClient(context.Background())
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				if len(mock.calls) != 0 {
					t.Fatalf("expected no dispatcher call on configuration error, got %v", mock.calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("initClient returned error: %v", err)
			}
			if mock.badUA != 0 {
				t.Fatalf("%d request(s) were sent without the browser user agent", mock.badUA)
			}
			if (mock.refreshed > 0) != tt.wantRefresh {
				t.Fatalf("refresh called = %d, want %v (calls: %v)", mock.refreshed, tt.wantRefresh, mock.calls)
			}
			if tt.wantRefresh && mock.calls[0] != wopansdk.KeyAppRefreshToken {
				t.Fatalf("first call = %q, want %q", mock.calls[0], wopansdk.KeyAppRefreshToken)
			}
			if d.AccessToken != tt.wantAccessToken {
				t.Fatalf("AccessToken = %q, want %q", d.AccessToken, tt.wantAccessToken)
			}
			if tt.wantRefresh && d.RefreshToken != "new-refresh" {
				t.Fatalf("RefreshToken = %q, want new-refresh", d.RefreshToken)
			}
			if d.defaultFamilyID != tt.wantFamilyID {
				t.Fatalf("defaultFamilyID = %q, want %q", d.defaultFamilyID, tt.wantFamilyID)
			}
			if d.clientMarkResolved != tt.wantMark {
				t.Fatalf("clientMarkResolved = %q, want %q", d.clientMarkResolved, tt.wantMark)
			}
		})
	}
}

// TestInitClientIdentityFallback covers the case the whole fork exists for: a
// token minted by the Android app cannot be refreshed with the PC/Web client
// pair, and the driver must find that out by itself.
func TestInitClientIdentityFallback(t *testing.T) {
	mock := &woPanMock{rejectRefreshes: 1}
	d := &Wopan{Addition: Addition{RefreshToken: "app-refresh-token"}}
	newTestClient(d, mock.transport(t))

	if err := d.initClient(context.Background()); err != nil {
		t.Fatalf("initClient returned error: %v", err)
	}
	if mock.refreshed != 2 {
		t.Fatalf("refresh attempts = %d, want 2 (one per client identity)", mock.refreshed)
	}
	if d.clientMarkResolved != "android" {
		t.Fatalf("clientMarkResolved = %q, want android", d.clientMarkResolved)
	}
	if got := d.client.ClientID(); got != wopansdk.ClientIDAndroid {
		t.Fatalf("clientId = %q, want %q", got, wopansdk.ClientIDAndroid)
	}
}

// TestInitClientBuiltinLogin covers phone+password: the driver logs in with the
// Android client identity instead of asking for a token.
func TestInitClientBuiltinLogin(t *testing.T) {
	mock := &woPanMock{}
	d := &Wopan{Addition: Addition{Phone: "13800000000", Password: "secret"}}
	newTestClient(d, mock.transport(t))

	if err := d.initClient(context.Background()); err != nil {
		t.Fatalf("initClient returned error: %v", err)
	}
	if len(mock.calls) == 0 || mock.calls[0] != wopansdk.KeyAppLoginAccount {
		t.Fatalf("first call = %v, want %q", mock.calls, wopansdk.KeyAppLoginAccount)
	}
	if got := d.client.ClientID(); got != wopansdk.ClientIDAndroid {
		t.Fatalf("clientId = %q, want %q", got, wopansdk.ClientIDAndroid)
	}
}

// TestLoginNeverSendsSmsImplicitly is the regression test for the message spam:
// a password login that stops at the SMS-code gate must never reach
// sendMessageCodeBase, however often Init runs. Sending a code is a separate,
// explicit action (SendSmsCode + the form button).
// filesResponse answers QueryAllFiles from the fixture and records the requested
// page size, so a test can assert the driver never sweeps a whole directory.
//
// The param is AES-encrypted with accessToken[:16]; the mock decrypts it with the
// same key so the parent id and page size are real values, not guesses.
func (m *woPanMock) filesResponse(t *testing.T, raw []byte) string {
	t.Helper()
	var req struct {
		Body struct {
			Param string `json:"param"`
		} `json:"body"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("decode QueryAllFiles body: %v", err)
	}
	plain := decryptWoParam(t, req.Body.Param, m.accessToken)

	var q struct {
		ParentDirectoryID string `json:"parentDirectoryId"`
		PageSize          int    `json:"pageSize"`
	}
	if err := json.Unmarshal([]byte(plain), &q); err != nil {
		t.Fatalf("decode QueryAllFiles param %q: %v", plain, err)
	}
	m.listCalls = append(m.listCalls, q.PageSize)

	out, err := json.Marshal(map[string]any{"files": m.files[q.ParentDirectoryID]})
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return string(out)
}

// decryptWoParam decrypts a dispatcher param with the AES-CBC key derived from
// the access token, mirroring what the SDK does.
func decryptWoParam(t *testing.T, param, accessToken string) string {
	t.Helper()
	key := accessToken
	if len(key) > 16 {
		key = key[:16]
	}
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		t.Fatalf("aes key: %v", err)
	}
	data, err := base64.StdEncoding.DecodeString(param)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, []byte(wopansdk.DefaultIV)).CryptBlocks(out, data)
	if len(out) == 0 {
		return ""
	}
	if pad := int(out[len(out)-1]); pad > 0 && pad <= len(out) {
		out = out[:len(out)-pad]
	}
	return string(out)
}

func TestLoginNeverSendsSmsImplicitly(t *testing.T) {
	mock := &woPanMock{smsGate: true}
	d := &Wopan{Addition: Addition{Phone: "13800000000", Password: "secret"}}
	newTestClient(d, mock.transport(t))

	for i := 0; i < 3; i++ {
		err := d.initClient(context.Background())
		if err == nil {
			t.Fatal("expected the SMS-code gate error, got nil")
		}
		if !strings.Contains(err.Error(), "发送短信验证码") {
			t.Fatalf("error should point at the send button, got: %v", err)
		}
	}
	if mock.smsSent != 0 {
		t.Fatalf("sendMessageCodeBase was called %d time(s) during Init", mock.smsSent)
	}
}

// TestSendSmsCodeIsExplicit checks the button action: exactly one request per
// call, and it does not depend on Init having run.
func TestSendSmsCodeIsExplicit(t *testing.T) {
	mock := &woPanMock{smsGate: true}
	d := &Wopan{Addition: Addition{Phone: "13800000000", Password: "secret"}}
	newTestClient(d, mock.transport(t))

	if err := d.SendSmsCode(context.Background()); err != nil {
		t.Fatalf("SendSmsCode returned error: %v", err)
	}
	if mock.smsSent != 1 {
		t.Fatalf("sendMessageCodeBase called %d time(s), want exactly 1", mock.smsSent)
	}
	// A second call is a second, separate user click.
	if err := d.SendSmsCode(context.Background()); err != nil {
		t.Fatalf("second SendSmsCode returned error: %v", err)
	}
	if mock.smsSent != 2 {
		t.Fatalf("sendMessageCodeBase called %d time(s) after two clicks, want 2", mock.smsSent)
	}
}

// TestGetDoesNotListWholeDirectory is the regression test for the "stuck in
// finishing" uploads: an existence check must resolve by name inside the parent,
// not by listing a directory that holds thousands of entries.
func TestGetDoesNotListWholeDirectory(t *testing.T) {
	mock := &woPanMock{accessToken: "0123456789abcdef", files: map[string][]map[string]any{
		"0": {
			{"id": "dir1", "name": "sub", "type": 0, "createTime": "20260101120000"},
			{"id": "f1", "fid": "fid1", "name": "target.bin", "type": 1, "size": 42,
				"createTime": "20260101120000"},
		},
		"dir1": {
			{"id": "f2", "fid": "fid2", "name": "inner.bin", "type": 1, "size": 7,
				"createTime": "20260101120000"},
		},
	}}
	d := &Wopan{Addition: Addition{AccessToken: "0123456789abcdef"}}
	mock.accessToken = "0123456789abcdef"
	newTestClient(d, mock.transport(t))
	d.client.SetAccessToken("0123456789abcdef")

	obj, err := d.Get(context.Background(), "/target.bin")
	if err != nil {
		t.Fatalf("Get(/target.bin) error: %v", err)
	}
	if obj.GetName() != "target.bin" || obj.IsDir() {
		t.Fatalf("unexpected obj: %+v", obj)
	}

	inner, err := d.Get(context.Background(), "/sub/inner.bin")
	if err != nil {
		t.Fatalf("Get(/sub/inner.bin) error: %v", err)
	}
	if inner.GetName() != "inner.bin" {
		t.Fatalf("unexpected obj: %+v", inner)
	}

	if _, err := d.Get(context.Background(), "/missing.bin"); err == nil {
		t.Fatal("expected ObjectNotFound for a missing name")
	}

	// The whole point: every lookup must have been a single small page, never a
	// full-directory sweep.
	for _, n := range mock.listCalls {
		if n > listPageSize {
			t.Fatalf("a listing asked for %d entries; existence checks must not page the whole directory", n)
		}
	}
	if len(mock.listCalls) == 0 {
		t.Fatal("expected the driver to query the parent directory")
	}
}

func TestSpaceAndSortMapping(t *testing.T) {
	spaces := map[string]string{
		"":                wopansdk.SpaceTypePersonal,
		"personal":        wopansdk.SpaceTypePersonal,
		"family":          wopansdk.SpaceTypeFamily,
		"private":         wopansdk.SpaceTypePrivate,
		"wechat_backup":   wopansdk.SpaceTypeWechatBack,
		"album_backup":    wopansdk.SpaceTypeAlbumBackup,
		"media_square":    wopansdk.SpaceTypeMediaSquare,
		"not-a-real-name": wopansdk.SpaceTypePersonal,
	}
	for in, want := range spaces {
		d := &Wopan{Addition: Addition{Space: in}}
		if got := d.getSpaceType(); got != want {
			t.Fatalf("getSpaceType(%q) = %q, want %q", in, got, want)
		}
	}

	// A storage configured before the space option existed used to switch to
	// the family space by filling family_id; that must keep working.
	legacy := &Wopan{Addition: Addition{FamilyID: "9"}}
	if got := legacy.getSpaceType(); got != wopansdk.SpaceTypeFamily {
		t.Fatalf("legacy getSpaceType() = %q, want %q", got, wopansdk.SpaceTypeFamily)
	}

	sorts := map[string]int{
		"":          wopansdk.SortTimeDesc,
		"time_desc": wopansdk.SortTimeDesc,
		"name_asc":  wopansdk.SortNameAsc,
		"name_desc": wopansdk.SortNameDesc,
		"time_asc":  wopansdk.SortTimeAsc,
		// options removed from the form must not fall through to a wrong value
		"size_asc": wopansdk.SortTimeDesc,
	}
	for in, want := range sorts {
		d := &Wopan{Addition: Addition{SortRule: in}}
		if got := d.getSortRule(); got != want {
			t.Fatalf("getSortRule(%q) = %d, want %d", in, got, want)
		}
	}
}
