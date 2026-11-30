package wopandriver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	stdpath "path"
	"strconv"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	wopansdk "github.com/OpenListTeam/wopan-sdk-go"
	"github.com/go-resty/resty/v2"
	pkgerrors "github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

// minAccessTokenLen mirrors the check inside the SDK: the first 16 bytes of the
// access token are used as the AES key of every dispatcher request, so a token
// shorter than that can never be used and must be refreshed first.
const minAccessTokenLen = 16

// upload2CRetryTimes is how many times a single part is retried by the SDK.
// Without it a single flaky 8 MiB part fails the whole upload.
const upload2CRetryTimes = 3

// listPageSize is the page size used when an entry is looked up by name. The
// server caps the page, so a directory with more entries falls back to paging.
const listPageSize = 100

// RootName is the display name of the mount root.
const RootName = "root"

type Wopan struct {
	model.Storage
	Addition
	client          *wopansdk.WoClient
	defaultFamilyID string
	vipLevel        string
	// clientMarkResolved is the client identity that actually worked, so the
	// auto-detection only costs one extra request per mount.
	clientMarkResolved string
}

// onTokenRefreshed keeps the driver storage in sync with the tokens issued by
// the SDK, so a refresh survives restarts.
func (d *Wopan) onTokenRefreshed(accessToken, refreshToken string) {
	d.setTokens(accessToken, refreshToken)
	op.MustSaveDriverStorage(d)
}

func (d *Wopan) setTokens(accessToken, refreshToken string) {
	if accessToken != "" {
		d.AccessToken = accessToken
	}
	if refreshToken != "" {
		d.RefreshToken = refreshToken
	}
}

func (d *Wopan) Config() driver.Config {
	return config
}

func (d *Wopan) GetAddition() driver.Additional {
	return &d.Addition
}

func (d *Wopan) Init(ctx context.Context) error {
	d.client = wopansdk.DefaultWithRefreshToken(d.RefreshToken)
	d.client.SetAccessToken(d.AccessToken)
	d.client.SetPhone(d.Phone)
	d.client.OnRefreshToken(d.onTokenRefreshed)
	d.applyClientCredentials(d.preferredClientMark())
	return d.initClient(ctx)
}

// preferredClientMark decides which client identity to try first.
//
//	explicit android/pc_web  -> that one
//	built-in login (phone)   -> android, because the login itself is the app's
//	pasted token             -> pc_web, the SDK's historical default
func (d *Wopan) preferredClientMark() string {
	switch d.ClientMark {
	case "android", "pc_web":
		return d.ClientMark
	}
	if d.usesBuiltinLogin() {
		return "android"
	}
	return "pc_web"
}

func (d *Wopan) usesBuiltinLogin() bool {
	return d.Phone != "" && (d.Password != "" || d.SmsCode != "")
}

// SendSmsCode is the manual "send me one SMS code" action behind the
// /api/admin/storage/wopan/send_sms_code endpoint.
//
// It exists because OpenList has no button control in the storage form and
// re-initialises a storage on every load: making the code request a side effect
// of saving turned a broken login into a stream of text messages. The frontend
// snippet in wopan_form.js calls this on an explicit click only.
func (d *Wopan) SendSmsCode(ctx context.Context) error {
	if d.Phone == "" {
		return errors.New("请先填写手机号（phone）")
	}
	// Reuse the client Init built when there is one (it carries the configured
	// transport, UA and credentials); otherwise build a throwaway one, which is
	// the case for the admin endpoint — it instantiates a fresh driver from the
	// stored addition just to send the code.
	client := d.client
	if client == nil {
		client = wopansdk.DefaultWithRefreshToken(d.RefreshToken)
		client.SetAccessToken(d.AccessToken)
		client.SetPhone(d.Phone)
		client.SetClientCredentials(d.resolveCredentials())
	}
	// Always apply it: initClient documents that the edge answers 403 without a
	// browser UA, and this action can be reached before Init has ever run (the
	// admin endpoint builds a driver straight from the stored addition).
	client.SetUserAgent(wopansdk.DefaultUA)
	if err := client.SendMessageCode(d.Phone, 1, "app_send", func(req *resty.Request) {
		req.SetContext(ctx)
	}); err != nil {
		return fmt.Errorf("发送短信验证码失败：%w", err)
	}
	return nil
}

// resolveCredentials returns the client identity the storage is configured with,
// following the same resolution order Init uses.
func (d *Wopan) resolveCredentials() (string, string) {
	mark := d.preferredClientMark()
	clientID, clientSecret := wopansdk.DefaultClientID, wopansdk.DefaultClientSecret
	switch mark {
	case "android":
		clientID, clientSecret = wopansdk.ClientIDAndroid, wopansdk.ClientSecretAndroid
	case "pc_web":
		clientID, clientSecret = wopansdk.ClientIDPCWeb, wopansdk.ClientSecretPCWeb
	}
	if d.ClientID != "" {
		clientID = d.ClientID
	}
	if d.ClientSecret != "" {
		clientSecret = d.ClientSecret
	}
	return clientID, clientSecret
}

// applyClientCredentials installs the credential pair, honouring the explicit
// overrides first.
func (d *Wopan) applyClientCredentials(mark string) {
	clientID, clientSecret := wopansdk.DefaultClientID, wopansdk.DefaultClientSecret
	switch mark {
	case "android":
		clientID, clientSecret = wopansdk.ClientIDAndroid, wopansdk.ClientSecretAndroid
	case "pc_web":
		clientID, clientSecret = wopansdk.ClientIDPCWeb, wopansdk.ClientSecretPCWeb
	}
	if d.ClientID != "" {
		clientID = d.ClientID
	}
	if d.ClientSecret != "" {
		clientSecret = d.ClientSecret
	}
	d.client.SetClientCredentials(clientID, clientSecret)
	d.clientMarkResolved = mark
}
func alternateClientMark(mark string) string {
	if mark == "android" {
		return "pc_web"
	}
	return "android"
}

// initClient prepares the client before any dispatcher request is served.
//
// Three things happen here, in this order:
//
//  1. The browser User-Agent must be applied to the underlying resty client.
//     The SDK only records it in WithUA/SetUA (and uses w.ua for upload2C), so
//     dispatcher requests would otherwise be sent with resty's default
//     "go-resty/..." UA, which the WoPan edge rejects with HTTP 403.
//  2. A usable token pair must exist: from the form, by refreshing, or by
//     logging in with phone+password (AppLoginAccount) / phone+sms code.
//  3. Optional data (family id, private-space psToken) is resolved.
func (d *Wopan) initClient(ctx context.Context) error {
	d.client.SetUserAgent(wopansdk.DefaultUA)

	if err := d.ensureTokens(ctx); err != nil {
		return err
	}
	if err := d.client.InitData(); err != nil {
		return fmt.Errorf("initialize user data: %w", err)
	}

	// The default family id is only an optimisation: an account without any
	// family group answers 120002/10002/10004 here, and that must not stop the
	// personal space from mounting.
	if fml, err := d.client.FamilyUserCurrentEncode(func(req *resty.Request) {
		req.SetContext(ctx)
	}); err == nil {
		d.defaultFamilyID = strconv.Itoa(fml.DefaultHomeId)
	}

	return d.initPrivateSpace(ctx)
}

// ensureTokens makes sure a usable access token is in memory.
func (d *Wopan) ensureTokens(ctx context.Context) error {
	if len(d.AccessToken) >= minAccessTokenLen {
		return nil
	}

	switch {
	case d.RefreshToken != "":
		if err := d.refreshWithFallback(ctx); err != nil {
			return fmt.Errorf("refresh access token: %w", err)
		}
	case d.usesBuiltinLogin():
		if err := d.login(ctx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("an access token of at least %d characters, a refresh token, or phone+password is required", minAccessTokenLen)
	}

	if accessToken, _ := d.client.GetToken(); len(accessToken) < minAccessTokenLen {
		return errors.New("the server returned an invalid access token")
	}
	d.setTokens(d.client.GetToken())
	return nil
}

// refreshWithFallback refreshes the token, retrying once with the other client
// identity when the configured one is rejected. That is what makes a token
// pasted from the Android app work without the user knowing about client ids.
func (d *Wopan) refreshWithFallback(ctx context.Context) error {
	err := d.client.RefreshToken()
	if err == nil {
		return nil
	}
	if d.ClientID != "" && d.ClientSecret != "" {
		return err // the user pinned the pair explicitly, do not second-guess it
	}
	firstErr := err
	alt := alternateClientMark(d.clientMarkResolved)
	d.applyClientCredentials(alt)
	if err := d.client.RefreshToken(); err != nil {
		// Restore the pair the user asked for so the error message matches the
		// configuration they see in the form.
		d.applyClientCredentials(alternateClientMark(alt))
		return fmt.Errorf("%w (also tried the %s client identity: %v)", firstErr, alt, err)
	}
	// The fallback worked: keep it. The tokens are already persisted by the
	// OnRefreshToken callback, which the SDK invokes after every refresh.
	return nil
}

// login exchanges the configured phone number for a token pair, replicating the
// Android app's AppLoginAccount / AppLoginByMobile.
//
// Nothing in here sends an SMS. Some accounts cannot log in with a password
// alone: the server answers {"needSmsCode":"1"} with no token. Getting a code is
// a separate, explicit action (SendSmsCode, wired to a button in the storage
// form), because OpenList re-initialises a storage on every load and an
// automatic request would spam the owner.
func (d *Wopan) login(ctx context.Context) error {
	opt := func(req *resty.Request) { req.SetContext(ctx) }
	clientID := d.client.ClientID()

	if d.SmsCode != "" {
		if _, err := d.client.AppLoginByMobile(d.Phone, d.SmsCode, d.Password, opt); err != nil {
			return d.loginError(err, clientID)
		}
		return nil
	}

	_, err := d.client.AppLoginAccount(d.Phone, d.Password, d.VerifyUUID, d.VerifyCode, opt)
	if err == nil {
		return nil
	}
	if errors.Is(err, wopansdk.ErrSmsCodeRequired) {
		return d.loginError(err, clientID)
	}
	// A rejected login can also mean "wrong client identity": retry once with the
	// other pair before giving up.
	if d.ClientID == "" && d.ClientSecret == "" {
		alt := alternateClientMark(d.clientMarkResolved)
		d.applyClientCredentials(alt)
		_, altErr := d.client.AppLoginAccount(d.Phone, d.Password, d.VerifyUUID, d.VerifyCode, opt)
		if altErr == nil {
			return nil
		}
		d.applyClientCredentials(alternateClientMark(alt))
		err = altErr
	}
	return d.loginError(err, clientID)
}

// Get resolves a single path without listing a whole directory.
//
// This driver used to leave driver.Getter unimplemented, so every existence check
// fell back to op.Get's "list the parent and search it" path. On a directory with
// thousands of entries each forced listing costs seconds, and one upload performs
// several of them (target exists? temp name exists? is the directory there?),
// which is why uploads sat in "finishing" long after the last chunk was sent.
//
// QueryAllFiles supports paging, so one small page answers the question.
func (d *Wopan) Get(ctx context.Context, path string) (model.Obj, error) {
	path = utils.FixAndCleanPath(path)
	if path == "/" {
		return &model.Object{
			ID:       d.RootFolderID,
			Name:     RootName,
			Modified: d.GetStorage().Modified,
			IsFolder: true,
		}, nil
	}

	dir, name := stdpath.Split(path)
	parentID, err := d.resolveDirID(ctx, utils.FixAndCleanPath(dir))
	if err != nil {
		return nil, err
	}

	obj, err := d.findEntry(ctx, parentID, name)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, pkgerrors.WithStack(errs.ObjectNotFound)
	}
	return obj, nil
}

// resolveDirID walks the directories of a path and returns the id of the last
// one. Only the directories on the path are queried, never their full contents.
func (d *Wopan) resolveDirID(ctx context.Context, dirPath string) (string, error) {
	if dirPath == "/" || dirPath == "" {
		return d.RootFolderID, nil
	}
	parentID := d.RootFolderID
	for _, segment := range strings.Split(strings.Trim(dirPath, "/"), "/") {
		if segment == "" {
			continue
		}
		found, err := d.findEntry(ctx, parentID, segment)
		if err != nil {
			return "", err
		}
		if found == nil || !found.IsFolder {
			return "", pkgerrors.WithStack(errs.ObjectNotFound)
		}
		parentID = found.ID
	}
	return parentID, nil
}

// findEntry returns the entry named name directly under parentID, or nil.
func (d *Wopan) findEntry(ctx context.Context, parentID, name string) (*Object, error) {
	for pageNum := 0; ; pageNum++ {
		data, err := d.client.QueryAllFiles(d.getSpaceType(), parentID, pageNum, listPageSize,
			wopansdk.SortTimeDesc, d.getFamilyID(), func(req *resty.Request) {
				req.SetContext(ctx)
			})
		if err != nil {
			return nil, err
		}
		for _, f := range data.Files {
			if f == nil || f.Name != name {
				continue
			}
			obj, err := fileToObj(f)
			if err != nil {
				return nil, err
			}
			typed, ok := obj.(*Object)
			if !ok {
				return nil, errors.New("unexpected object type")
			}
			return typed, nil
		}
		if len(data.Files) < listPageSize {
			return nil, nil
		}
	}
}

// loginError turns the SDK's signals into something a storage-form user can act
// on: the SMS-code gate, the captcha link, and the credential-pair hint.
func (d *Wopan) loginError(err error, clientID string) error {
	switch {
	case errors.Is(err, wopansdk.ErrSmsCodeRequired):
		return fmt.Errorf("这个账号不能只用密码登录，服务端要求短信验证码（clientId=%s）。"+
			"本驱动不会自动发短信：请在存储编辑页点「发送短信验证码」按钮（每次点击只发一条），"+
			"收到后填进 sms_code 再保存", clientID)
	case errors.Is(err, wopansdk.ErrVerificationCodeRequired):
		return fmt.Errorf("联通云盘要求图形验证码：先用任意 uuid 打开 %s/api-user/getverifycode?uuid=<uuid> 看图"+
			"（把 <uuid> 换成你自己生成的随机串），再把该串填进 verify_uuid、图上字符填进 verify_code，然后重新挂载。"+
			"当前 clientId=%s", wopansdk.DefaultBaseURL, clientID)
	}
	return fmt.Errorf("login failed: %w (clientId=%s; if the password is correct, try switching client_mark)", err, clientID)
}

// initPrivateSpace resolves the psToken of the private space, which is not part
// of any token pair: it comes from a separate password login.
func (d *Wopan) initPrivateSpace(ctx context.Context) error {
	spaceType := d.getSpaceType()
	if spaceType != wopansdk.SpaceTypePrivate {
		return nil
	}
	if d.PsToken != "" {
		d.client.SetPsToken(d.PsToken)
		return nil
	}
	if d.PrivatePwd == "" {
		return errors.New("the private space needs private_space_password or ps_token")
	}
	return d.client.PrivateSpaceLogin(d.PrivatePwd, func(req *resty.Request) {
		req.SetContext(ctx)
	})
}

func (d *Wopan) Drop(ctx context.Context) error {
	return nil
}

func (d *Wopan) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	var res []model.Obj
	// The server pages from 0 (the app also sends pageNum "0" for the first
	// page) and sortRule has to be forwarded or the sort_rule option does
	// nothing at all.
	pageNum := 0
	pageSize := 100
	sortRule := d.getSortRule()
	for {
		data, err := d.client.QueryAllFiles(d.getSpaceType(), dir.GetID(), pageNum, pageSize, sortRule, d.getFamilyID(), func(req *resty.Request) {
			req.SetContext(ctx)
		})
		if err != nil {
			return nil, err
		}
		objs, err := utils.SliceConvert(data.Files, fileToObj)
		if err != nil {
			return nil, err
		}
		res = append(res, objs...)
		if len(data.Files) < pageSize {
			break
		}
		pageNum++
	}
	return res, nil
}

func (d *Wopan) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	f, ok := file.(*Object)
	if !ok {
		return nil, fmt.Errorf("unable to convert file to Object")
	}
	res, err := d.client.GetDownloadUrlV2([]string{f.FID}, func(req *resty.Request) {
		req.SetContext(ctx)
	})
	if err != nil {
		return nil, err
	}
	if len(res.List) == 0 {
		return nil, errors.New("empty download url list")
	}
	entry := res.List[0]
	// entry.M3u8 (HLS playlist) and entry.VideoDuration are decoded by the SDK as
	// well; the download URL stays the default here because Link is also used for
	// saving the original file, and m3u8 is a transcoded stream.
	return &model.Link{URL: entry.DownloadUrl}, nil
}

func (d *Wopan) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) error {
	// CreateDirectory only takes familyId when the target really is a family
	// space; the app omits the field entirely otherwise
	// (CreateDirectoryRequest.bodyObject checks isEmpty first). Passing the
	// default family id together with spaceType=0 asks the server to create a
	// folder in the family space the caller did not select.
	spaceType := d.getSpaceType()
	familyID := ""
	if spaceType == wopansdk.SpaceTypeFamily {
		familyID = d.getFamilyID()
	}
	_, err := d.client.CreateDirectory(spaceType, parentDir.GetID(), dirName, familyID, func(req *resty.Request) {
		req.SetContext(ctx)
	})
	return err
}

func (d *Wopan) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	dirList := make([]string, 0)
	fileList := make([]string, 0)
	if srcObj.IsDir() {
		dirList = append(dirList, srcObj.GetID())
	} else {
		fileList = append(fileList, srcObj.GetID())
	}
	return d.client.MoveFile(dirList, fileList, dstDir.GetID(),
		d.getSpaceType(), d.getSpaceType(),
		d.getFamilyID(), d.getFamilyID(), func(req *resty.Request) {
			req.SetContext(ctx)
		})
}

func (d *Wopan) Rename(ctx context.Context, srcObj model.Obj, newName string) error {
	_type := 1
	if srcObj.IsDir() {
		_type = 0
	}
	return d.client.RenameFileOrDirectory(d.getSpaceType(), _type, srcObj.GetID(), newName, d.getFamilyID(), func(req *resty.Request) {
		req.SetContext(ctx)
	})
}

func (d *Wopan) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	dirList := make([]string, 0)
	fileList := make([]string, 0)
	if srcObj.IsDir() {
		dirList = append(dirList, srcObj.GetID())
	} else {
		fileList = append(fileList, srcObj.GetID())
	}
	return d.client.CopyFile(dirList, fileList, dstDir.GetID(),
		d.getSpaceType(), d.getSpaceType(),
		d.getFamilyID(), d.getFamilyID(), func(req *resty.Request) {
			req.SetContext(ctx)
		})
}

func (d *Wopan) Remove(ctx context.Context, obj model.Obj) error {
	dirList := make([]string, 0)
	fileList := make([]string, 0)
	if obj.IsDir() {
		dirList = append(dirList, obj.GetID())
	} else {
		fileList = append(fileList, obj.GetID())
	}
	return d.client.DeleteFile(d.getSpaceType(), d.getVipLevel(ctx), dirList, fileList, func(req *resty.Request) {
		req.SetContext(ctx)
	})
}

func (d *Wopan) Put(ctx context.Context, dstDir model.Obj, stream model.FileStreamer, up driver.UpdateProgress) error {
	// upload2C needs a known length: totalPart is derived from it and fileSize is
	// sent to the server, so a negative size produces a rejected request (HTTP
	// 400). The S3 gateway hands over an HTTP body whose length is unknown, which
	// is exactly that case. Spool it to a real file first, like the app does
	// (it always uploads from a local file).
	size := stream.GetSize()
	src, seekable, cleanup, err := d.uploadSource(ctx, stream, size)
	if err != nil {
		return err
	}
	defer cleanup()
	if size < 0 {
		if f, ok := src.(*os.File); ok {
			st, statErr := f.Stat()
			if statErr != nil {
				return fmt.Errorf("determine upload size: %w", statErr)
			}
			size = st.Size()
		}
	}
	// Retrying a part means rewinding it. When the source cannot rewind, retries
	// would fail with a seek error, so they are disabled instead of pretending.
	retryTimes := upload2CRetryTimes
	if !seekable {
		retryTimes = 0
	}
	if size < 0 {
		return fmt.Errorf("cannot upload %q: size is %d", stream.GetName(), size)
	}
	if size == 0 {
		// WoPan itself refuses empty files: the app validates fileSize != 0 before
		// it even registers an upload (UploadTask.java:676, error 10000), and
		// upload2C answers HTTP 400 for a zero-length part (measured). Failing here
		// with a clear message stops tools such as kopia/rclone from retrying a
		// write that can never succeed.
		return fmt.Errorf("%w: WoPan 不支持 0 字节文件（%q）", errs.NotSupport, stream.GetName())
	}

	// upload2C retries a part by rewinding, so ask for the rate-limited view that
	// really is seekable. The plain RateLimitReader does not expose Seek on
	// purpose: other callers use that assertion to decide whether a body can be
	// buffered and replayed.
	var content io.Reader = driver.NewLimitedUploadStream(ctx, src)
	if seekable {
		if sk, ok := driver.NewSeekableLimitedUploadStream(ctx, src); ok {
			content = sk
		}
	}
	_, err = d.client.Upload2C(d.getSpaceType(), wopansdk.Upload2CFile{
		Name:        stream.GetName(),
		Size:        size,
		Content:     content,
		ContentType: stream.GetMimetype(),
	}, dstDir.GetID(), d.getFamilyID(), wopansdk.Upload2COption{
		OnProgress: func(current, total int64) {
			up(100 * float64(current) / float64(total))
		},
		// Per-part timing. Without it a slow upload cannot be attributed: the
		// transfer, the dispatcher calls around it and the server-side merge all
		// look the same from the outside.
		OnPartDone: func(partIndex, partSize int64, elapsed time.Duration) {
			kib := float64(partSize) / 1024
			rate := 0.0
			if elapsed > 0 {
				rate = kib / elapsed.Seconds()
			}
			log.Infof("[wopan] part %d done: %.1f MiB in %.2fs (%.0f KiB/s) file=%s",
				partIndex, float64(partSize)/1024/1024, elapsed.Seconds(), rate, stream.GetName())
		},
		Ctx:        ctx,
		RetryTimes: retryTimes,
	})
	return err
}

// uploadSource returns the reader to upload from, and reports whether it can be
// rewound (which is what part retries need).
//
// Spooling to disk is only done when the length is unknown, because upload2C
// derives totalPart from the size and sends it to the server: without a length
// the request is rejected. A known-size stream is uploaded straight through --
// copying it to a temp file first would write every byte to disk twice, and the
// S3 gateway already stores multipart parts on disk, so that doubles the wear for
// nothing. The cost of not spooling is that a rewind is impossible, so the caller
// must then disable retries instead.
func (d *Wopan) uploadSource(ctx context.Context, stream model.FileStreamer, size int64) (io.Reader, bool, func(), error) {
	cleanup := func() {}

	if f := stream.GetFile(); f != nil {
		if _, ok := interface{}(f).(io.Seeker); ok {
			return f, true, cleanup, nil
		}
		if size > 0 {
			// Real file without seek support: stream it, no retries.
			return f, false, cleanup, nil
		}
	}

	if size >= 0 {
		// Length is known, so no spooling is needed. The stream may or may not be
		// seekable; uploadSourceWithSeek decides that on the interface.
		if _, seekable := stream.(io.Seeker); seekable {
			return stream, true, cleanup, nil
		}
		return stream, false, cleanup, nil
	}

	// Unknown length: copy the body out once so the upload has a size. This is the
	// S3 PutObject path, where the request body has no Content-Length.
	tmp, err := os.CreateTemp("", "wopan-upload-*")
	if err != nil {
		return nil, false, cleanup, fmt.Errorf("create temp file: %w", err)
	}
	cleanup = func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
	if _, err := io.Copy(tmp, stream); err != nil {
		cleanup()
		return nil, false, func() {}, fmt.Errorf("spool upload body: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, false, func() {}, fmt.Errorf("rewind temp file: %w", err)
	}
	return tmp, true, cleanup, nil
}

func (d *Wopan) GetDetails(ctx context.Context) (*model.StorageDetails, error) {
	quota, err := d.client.QueryCloudUsageInfo()
	if err != nil {
		return nil, err
	}
	total, err := strconv.ParseInt(quota.UsageInfo.ByteTotalSize, 10, 64)
	if err != nil {
		return nil, err
	}
	// QueryCloudUsageInfo already carries the membership level; keep it so
	// Remove does not have to fetch it again.
	if quota.VipLevel != "" {
		d.vipLevel = quota.VipLevel
	}
	return &model.StorageDetails{
		DiskUsage: model.DiskUsage{
			TotalSpace: total,
			UsedSpace:  quota.UsageInfo.ByteUsedSize,
		},
	}, nil
}

var _ driver.Driver = (*Wopan)(nil)
var _ driver.WithDetails = (*Wopan)(nil)

// Getter: without it every existence check lists the whole parent directory,
// which is what made uploads stall after the last chunk.
var _ driver.Getter = (*Wopan)(nil)
