//go:build cgo

package gui

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"image/color"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"

	"zz/internal/buildinfo"
	"zz/internal/clientconfig"
	"zz/internal/passpolicy"
	"zz/internal/transport"
	"zz/internal/updater"
)

// showSettingsDialog 展示 C6:连接 / 行为 / 本地端口 / 设备证书 / 关于。
// 顶部分区标题 + 统一页头,底部「取消 / 保存」。表单标签与按键文案保持不变以兼容测试。
func showSettingsDialog(g *gui) {
	g.mu.Lock()
	cfg := g.cfg
	g.mu.Unlock()

	server := widget.NewEntry()
	server.SetText(cfg.ServerAddr)
	alt := widget.NewEntry()
	alt.SetText(cfg.AltServer)
	pin := widget.NewEntry()
	pin.SetText(cfg.ServerPin)
	user := widget.NewEntry()
	user.SetText(cfg.User)
	remember := widget.NewCheck("记住账号", nil)
	remember.SetChecked(cfg.RememberUser)
	autoStart := widget.NewCheck("开机自启(写入登录项)", nil)
	autoStart.SetChecked(cfg.AutoStart)
	autoEnable := widget.NewCheck("启动时恢复上次启用的通道(新通道默认不启用)", nil)
	autoEnable.SetChecked(cfg.AutoEnable)
	refresh := widget.NewSlider(5, 300)
	refresh.Step = 5
	refresh.SetValue(float64(maxInt(cfg.RefreshSecs, 5)))
	refreshLabel := widget.NewLabel(fmt.Sprintf("界面刷新: %ds", maxInt(cfg.RefreshSecs, 5)))
	refreshLabel.Importance = widget.LowImportance
	refresh.OnChanged = func(v float64) {
		refreshLabel.SetText(fmt.Sprintf("界面刷新: %ds", int(v)))
	}
	portMin := widget.NewEntry()
	portMin.SetText(strconv.Itoa(cfg.PortMin))
	portMax := widget.NewEntry()
	portMax.SetText(strconv.Itoa(cfg.PortMax))

	fpText := deviceFingerprint()
	fpLabel := widget.NewLabel(fpText)
	fpLabel.Wrapping = fyne.TextWrapBreak
	fpLabel.Importance = widget.LowImportance
	copyFP := widget.NewButton("复制", func() {
		g.win.Clipboard().SetContent(fpText)
		g.diag.add("已复制设备指纹")
	})
	// 软件更新控件:在“检查更新”按钮闭包里引用,故先声明。
	autoUpdate := widget.NewCheck("自动检查更新", nil)
	autoUpdate.SetChecked(cfg.UpdateAutoCheck)
	channelSel := widget.NewSelect([]string{"稳定版", "测试版"}, nil)
	channelSel.SetSelected("稳定版")
	updateURL := widget.NewEntry()
	updateURL.SetText(cfg.UpdateURL)
	updateURL.SetPlaceHolder("https://console.example.com:7001")
	updateRepo := widget.NewEntry()
	updateRepo.SetText(cfg.UpdateGitHubRepo)
	updateRepo.SetPlaceHolder("owner/repo(留空则用内置仓库)")
	updateMirror := widget.NewEntry()
	updateMirror.SetText(cfg.UpdateMirror)
	updateMirror.SetPlaceHolder("https://ghfast.top/(拼在 GitHub 地址前,留空则不加速)")
	updateChip := canvas.NewText("未检查", colTextMuted)
	updateChip.TextSize = 12
	updateChip.TextStyle = fyne.TextStyle{Bold: true}
	var update *widget.Button
	update = widget.NewButton("检查更新", func() {
		ch := "stable"
		if channelSel.Selected == "测试版" {
			ch = "beta"
		}
		src, err := updateSourceFromValues(updateURL.Text, updateRepo.Text, updateMirror.Text)
		if err != nil {
			dialog.ShowError(err, g.win)
			return
		}
		startUpdateCheck(g, src, ch, updateChip, update)
	})
	// 主操作按钮:用品牌色强调,避免落在表单里被拉成一条通栏空条、看不出是个按钮。
	update.Importance = widget.HighImportance
	// 更新源变化即时反馈:可解析则启用按钮,否则置灰并提示未配置/格式错误。
	refreshUpdateSource := func() {
		if _, err := updateSourceFromValues(updateURL.Text, updateRepo.Text, updateMirror.Text); err != nil {
			update.Disable()
			updateChip.Text = "未配置更新源"
			updateChip.Color = colWarning
		} else {
			update.Enable()
			updateChip.Text = "未检查"
			updateChip.Color = colTextMuted
		}
		updateChip.Refresh()
	}
	updateURL.OnChanged = func(string) { refreshUpdateSource() }
	updateRepo.OnChanged = func(string) { refreshUpdateSource() }
	updateMirror.OnChanged = func(string) { refreshUpdateSource() }
	refreshUpdateSource()

	reissue := widget.NewButton("重新签发", func() {
		if g.client == nil {
			dialog.ShowInformation("设备证书", "请先登录。", g.win)
			return
		}
		pass := widget.NewPasswordEntry()
		d := dialog.NewForm("重新签发设备证书", "签发", "取消", []*widget.FormItem{
			widget.NewFormItem("登录密码", pass),
			widget.NewFormItem("", widget.NewLabel("重签会吊销本账号已有的设备证书,再签发一张新的;其它设备需要重新登录。")),
		}, func(ok bool) {
			if !ok {
				return
			}
			if strings.TrimSpace(pass.Text) == "" {
				dialog.ShowInformation("设备证书", "需要输入登录密码。", g.win)
				return
			}
			if err := g.client.ReissueDevice(pass.Text); err != nil {
				dialog.ShowError(err, g.win)
				return
			}
			g.diag.add("设备证书已重新签发")
			dialog.ShowInformation("设备证书", "已吊销旧证书并签发新证书。", g.win)
		}, g.win)
		d.Resize(fyne.NewSize(520, 260))
		d.Show()
	})

	changePass := widget.NewButton("修改密码", func() {
		showChangePasswordDialog(g)
	})

	muted := func(s string) *widget.Label {
		l := widget.NewLabel(s)
		l.Importance = widget.LowImportance
		return l
	}
	// heading 是每个分区的小标题:品牌色圆点 + 加粗文字。
	heading := func(title string) fyne.CanvasObject {
		return container.NewHBox(
			newChip(" ", colBrand, colBrand),
			widget.NewLabelWithStyle(title, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		)
	}

	// 软件更新分区的控件已在上面(update 按钮前)声明。

	// 每个分区一个独立 Form,右侧一次只显示一个;左导航切换可见性。
	mkSection := func(title string, items ...*widget.FormItem) *fyne.Container {
		form := widget.NewForm(items...)
		return container.NewVBox(heading(title), widget.NewSeparator(), form)
	}
	sections := []struct {
		name string
		body *fyne.Container
	}{
		{"连接", mkSection("连接",
			widget.NewFormItem("主服务器", server),
			widget.NewFormItem("备用服务器", alt),
			widget.NewFormItem("服务器指纹", pin),
			widget.NewFormItem("账号", user),
			widget.NewFormItem("", remember),
		)},
		{"行为", mkSection("行为",
			widget.NewFormItem("", autoStart),
			widget.NewFormItem("", autoEnable),
			widget.NewFormItem("刷新", refresh),
			widget.NewFormItem("", refreshLabel),
		)},
		{"本地端口", mkSection("本地端口",
			widget.NewFormItem("本地端口起", portMin),
			widget.NewFormItem("本地端口止", portMax),
			widget.NewFormItem("", muted("客户端只监听 127.0.0.1;端口占用会自动顺延。")),
		)},
		{"账号安全", mkSection("账号安全",
			widget.NewFormItem("", changePass),
			widget.NewFormItem("", muted("修改后当前连接继续可用;下次登录及断线重连需使用新密码。")),
		)},
		{"设备证书", mkSection("设备证书",
			widget.NewFormItem("设备证书", widget.NewLabel(certSummary(g))),
			widget.NewFormItem("", reissue),
			widget.NewFormItem("设备指纹", container.NewBorder(nil, nil, nil, copyFP, fpLabel)),
		)},
		{"软件更新", mkSection("软件更新",
			widget.NewFormItem("当前版本", container.NewHBox(widget.NewLabel(buildinfo.Version), updateChip)),
			widget.NewFormItem("更新通道", channelSel),
			widget.NewFormItem("更新地址", updateURL),
			widget.NewFormItem("GitHub 仓库", updateRepo),
			widget.NewFormItem("下载加速源", updateMirror),
			widget.NewFormItem("", autoUpdate),
			// 按钮放进 HBox 里左对齐、保持紧凑;直接作为表单值会被 Form 拉伸成通栏空条。
			widget.NewFormItem("检查更新", container.NewHBox(update)),
			widget.NewFormItem("", muted("GitHub 仓库非空时优先从该仓库 Release 取更新,否则用更新地址指向的控制台;两者都留空则用安装包内置仓库。下载加速源是国内加速 GitHub 安装包下载的前缀,会拼在完整 GitHub 地址之前(如 https://ghfast.top/https://github.com/...);版本清单仍直连 GitHub 校验 sha256。有通道正在使用时会提示先断开再安装。")),
		)},
		{"关于", mkSection("关于",
			widget.NewFormItem("日志目录", widget.NewLabel(stateDir()+" (保留 7 天)")),
			widget.NewFormItem("提示", muted("改服务器/账号后需重新登录生效;换机需管理员吊销旧证书。")),
		)},
	}

	// 左导航:固定宽度、左对齐的文字项。未选中用低重要度(纯文字、无底色),
	// 选中用高重要度(品牌蓝底),贴近线框稿的“文字导航 + 蓝色选中条”。
	nav := container.NewVBox()
	navBtns := make([]*widget.Button, len(sections))
	var showSection func(int)
	for i := range sections {
		idx := i
		navBtns[idx] = widget.NewButton(sections[idx].name, func() { showSection(idx) })
		navBtns[idx].Alignment = widget.ButtonAlignLeading
		navBtns[idx].Importance = widget.LowImportance
		nav.Add(container.NewGridWrap(fyne.NewSize(168, 40), navBtns[idx]))
	}
	// 右侧:所有分区都在树中(仅切可见性),放进滚动容器。
	stackObjs := make([]fyne.CanvasObject, len(sections))
	for i := range sections {
		stackObjs[i] = sections[i].body
	}
	right := container.NewStack(stackObjs...)
	showSection = func(sel int) {
		for i := range sections {
			if i == sel {
				sections[i].body.Show()
				navBtns[i].Importance = widget.HighImportance
			} else {
				sections[i].body.Hide()
				navBtns[i].Importance = widget.LowImportance
			}
			navBtns[i].Refresh()
		}
	}
	showSection(0)

	// 左导航、右侧内容各是一张白卡,铺在浅灰页面上:左右分层、和卡片视觉统一。
	panel := func(obj fyne.CanvasObject) fyne.CanvasObject {
		bg := canvas.NewRectangle(colSurface)
		bg.CornerRadius = 12
		bg.StrokeColor = colBorder
		bg.StrokeWidth = 1
		bg.Shadow = canvas.Shadow{
			Color:      color.NRGBA{R: 16, G: 24, B: 40, A: 18},
			BlurRadius: 8,
			Offset:     fyne.NewPos(0, 2),
			Variant:    canvas.BoxShadow,
		}
		inner := container.New(layout.NewCustomPaddedLayout(14, 14, 14, 14), obj)
		return container.NewStack(bg, inner)
	}
	navPanel := panel(nav)
	rightPanel := panel(container.NewVScroll(right))
	body := container.NewBorder(nil, nil, navPanel, nil,
		container.New(layout.NewCustomPaddedLayout(0, 0, 0, 10), rightPanel),
	)

	// save 校验并落盘;返回 (ok, changedServer)。changedServer 由调用方在关闭对话框后再提示。
	save := func() (bool, bool) {
		addr := strings.TrimSpace(server.Text)
		p := strings.TrimSpace(pin.Text)
		if addr == "" {
			dialog.ShowInformation("设置", "服务器地址不能为空。", g.win)
			return false, false
		}
		if _, err := transport.ParsePin(p); err != nil {
			dialog.ShowInformation("设置", "服务器指纹格式不对: "+err.Error(), g.win)
			return false, false
		}
		pmin, err1 := strconv.Atoi(strings.TrimSpace(portMin.Text))
		pmax, err2 := strconv.Atoi(strings.TrimSpace(portMax.Text))
		if err1 != nil || err2 != nil || pmin <= 0 || pmax < pmin || pmax > 65535 {
			dialog.ShowInformation("设置", "端口范围不合法(应为 1..65535 且起 ≤ 止)。", g.win)
			return false, false
		}
		repo, rerr := normalizeUpdateRepo(updateRepo.Text)
		if rerr != nil {
			dialog.ShowInformation("设置", rerr.Error(), g.win)
			return false, false
		}
		mirror, merr := normalizeUpdateMirror(updateMirror.Text)
		if merr != nil {
			dialog.ShowInformation("设置", merr.Error(), g.win)
			return false, false
		}
		updateAddr := strings.TrimSpace(updateURL.Text)
		if _, uerr := updateSourceFromValues(updateAddr, repo, mirror); uerr != nil {
			dialog.ShowInformation("设置", uerr.Error(), g.win)
			return false, false
		}
		next := ClientConfig{
			ServerAddr: addr, ServerPin: p, User: strings.TrimSpace(user.Text),
			RememberUser: remember.Checked, AutoStart: autoStart.Checked, AutoEnable: autoEnable.Checked,
			RefreshSecs: int(refresh.Value), PortMin: pmin, PortMax: pmax, AltServer: strings.TrimSpace(alt.Text),
			UpdateURL:        updateAddr,
			UpdateGitHubRepo: repo,
			UpdateMirror:     mirror,
			UpdateAutoCheck:  autoUpdate.Checked,
			EnabledChannels:  cfg.EnabledChannels, // 保留已记住的启用集合,不被设置保存覆盖
		}
		if err := saveClientConfig(next); err != nil {
			dialog.ShowError(err, g.win)
			return false, false
		}
		if err := autoStartFn(next.AutoStart); err != nil {
			dialog.ShowInformation("开机自启", "设置失败: "+err.Error(), g.win)
		}
		g.mu.Lock()
		changedServer := g.cfg.ServerAddr != next.ServerAddr || g.cfg.ServerPin != next.ServerPin || g.cfg.User != next.User
		g.cfg = next
		g.mu.Unlock()
		if g.client != nil {
			g.client.SetPortRange(pmin, pmax)
			g.client.SetServers(addr, next.AltServer)
		}
		g.diag.add(fmt.Sprintf("设置已保存:刷新 %ds,端口 %d-%d", next.RefreshSecs, pmin, pmax))
		return true, changedServer
	}

	var d *dialog.CustomDialog
	cancel := widget.NewButton("取消", func() {
		if d != nil {
			d.Hide()
		}
	})
	saveBtn := widget.NewButton("保存", func() {
		ok, changedServer := save()
		if !ok {
			return // 校验失败:保留设置页,顶部提示错误
		}
		if d != nil {
			d.Hide()
		}
		if changedServer {
			dialog.ShowInformation("设置", "服务器/账号已保存,请退出登录后重新登录生效。", g.win)
		}
	})
	saveBtn.Importance = widget.HighImportance

	// 页头:固定尺寸品牌方块(绝不能被 Border 拉成竖条)+ 标题/副标题。
	header := container.NewBorder(nil, nil,
		container.NewHBox(brandBadge(36)), nil,
		container.NewVBox(
			widget.NewLabelWithStyle("应用设置", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
			muted("连接 · 行为 · 端口 · 证书 · 更新 · 关于"),
		),
	)
	footer := container.NewBorder(
		widget.NewSeparator(), nil, nil,
		container.NewHBox(cancel, saveBtn), nil,
	)
	content := container.NewBorder(
		container.NewPadded(header),
		container.NewPadded(footer),
		nil, nil,
		body,
	)
	// 浅灰页面底 + 两张白色卡片(左导航 / 右内容),拉开层次。
	root := container.NewStack(canvas.NewRectangle(colBg), content)

	d = dialog.NewCustomWithoutButtons("设置", root, g.win)
	d.Resize(fyne.NewSize(900, 640))
	d.Show()
}

// showChangePasswordDialog 弹出改密对话框:当前密码 / 新密码 / 确认新密码,
// 前端校验一致性与强度后调内核自助改密。改密不中断当前连接。
func showChangePasswordDialog(g *gui) {
	if g.client == nil {
		dialog.ShowInformation("修改密码", "请先登录。", g.win)
		return
	}
	oldPass := widget.NewPasswordEntry()
	newPass := widget.NewPasswordEntry()
	confirm := widget.NewPasswordEntry()
	d := dialog.NewForm("修改密码", "确定", "取消", []*widget.FormItem{
		widget.NewFormItem("当前密码", oldPass),
		widget.NewFormItem("新密码", newPass),
		widget.NewFormItem("确认新密码", confirm),
		widget.NewFormItem("", widget.NewLabel("至少 8 位且含字母和数字。改密后下次登录使用新密码。")),
	}, func(ok bool) {
		if !ok {
			return
		}
		if strings.TrimSpace(oldPass.Text) == "" {
			dialog.ShowInformation("修改密码", "请输入当前密码。", g.win)
			return
		}
		if newPass.Text != confirm.Text {
			dialog.ShowInformation("修改密码", "两次输入的新密码不一致。", g.win)
			return
		}
		if err := passpolicy.Validate(newPass.Text); err != nil {
			dialog.ShowInformation("修改密码", err.Error(), g.win)
			return
		}
		if newPass.Text == oldPass.Text {
			dialog.ShowInformation("修改密码", "新密码不能与当前密码相同。", g.win)
			return
		}
		if err := g.client.ChangePassword(oldPass.Text, newPass.Text); err != nil {
			dialog.ShowError(err, g.win)
			return
		}
		g.diag.add("密码已修改,需重新登录")
		dialog.ShowInformation("修改密码", "密码已修改。当前连接继续可用;下次登录请使用新密码。", g.win)
	}, g.win)
	d.Resize(fyne.NewSize(520, 300))
	d.Show()
}

func certSummary(g *gui) string {
	local := deviceCertInfo()
	if g.client == nil {
		return local
	}
	n, q := g.client.CertInfo()
	return fmt.Sprintf("账号已用 %d/%d;本机 %s", n, q, local)
}

func deviceCertInfo() string {
	b, err := os.ReadFile(filepath.Join(stateDir(), "device.crt"))
	if err != nil {
		return "未登记(登录后自动签发)"
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return "证书文件损坏"
	}
	crt, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "证书解析失败"
	}
	return fmt.Sprintf("序列号 %s · 到期 %s", crt.SerialNumber.String(), crt.NotAfter.Format("2006-01-02"))
}

func deviceFingerprint() string {
	b, err := os.ReadFile(filepath.Join(stateDir(), "device.crt"))
	if err != nil {
		return "未登记"
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return "-"
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:])
}

// certExpiryWarning 在证书到期前 30 天提醒重新签发。
func certExpiryWarning() string {
	b, err := os.ReadFile(filepath.Join(stateDir(), "device.crt"))
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return ""
	}
	crt, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	left := time.Until(crt.NotAfter)
	switch {
	case left <= 0:
		return "设备证书已过期,请重新签发"
	case left <= 30*24*time.Hour:
		return fmt.Sprintf("设备证书 %d 天后到期,请重新签发", int(left.Hours()/24))
	default:
		return ""
	}
}

// normalizeUpdateRepo 校验并规范化「owner/repo」形式的 GitHub 更新仓库;空串原样返回。
func normalizeUpdateRepo(repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", nil
	}
	owner, name, ok := strings.Cut(repo, "/")
	owner, name = strings.TrimSpace(owner), strings.TrimSpace(name)
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("更新仓库格式应为 owner/repo: %q", repo)
	}
	return owner + "/" + name, nil
}

// normalizeUpdateMirror 校验下载加速源前缀(可选):空串原样返回;非空须为 http(s):// 地址,
// 去掉末尾斜杠。它只用于加速安装包下载(拼在完整 GitHub 地址前),清单仍直连 GitHub 校验。
func normalizeUpdateMirror(mirror string) (string, error) {
	raw := strings.TrimSpace(mirror)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("下载加速源应为 http(s):// 开头的完整地址: %q", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// updateSourceFromValues 依据界面上的「更新地址 / GitHub 仓库 / 下载加速源」构造更新源:
// 仓库非空且合法时优先 GitHub;否则用更新地址;两者都为空时回落安装包内置仓库。
// 下载加速源仅对 GitHub 源生效(拼在安装包地址前加速),控制台源不走加速。
func updateSourceFromValues(urlText, repoText, mirrorText string) (updater.Source, error) {
	repo, err := normalizeUpdateRepo(repoText)
	if err != nil {
		return updater.Source{}, err
	}
	mirror, merr := normalizeUpdateMirror(mirrorText)
	if merr != nil {
		return updater.Source{}, merr
	}
	if repo == "" && strings.TrimSpace(urlText) == "" {
		repo = strings.TrimSpace(clientconfig.BuiltinUpdateGitHubRepo)
	}
	if repo != "" {
		owner, name, _ := strings.Cut(repo, "/")
		return updater.Source{GitHub: &updater.GitHubRepo{Owner: owner, Repo: name, Mirror: mirror}}, nil
	}
	raw := strings.TrimSpace(urlText)
	u, perr := url.Parse(raw)
	if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return updater.Source{}, fmt.Errorf("更新地址应为 http(s):// 开头的完整地址: %q", raw)
	}
	return updater.Source{BaseURL: strings.TrimRight(raw, "/")}, nil
}

// parseUpdateSource 依据配置决定更新源(update_github_repo 优先,其次 update_url,
// 都为空时回落安装包内置仓库);update_mirror 是加速前缀,仅加速 GitHub 安装包下载。
func parseUpdateSource(cfg ClientConfig) (updater.Source, error) {
	return updateSourceFromValues(cfg.UpdateURL, cfg.UpdateGitHubRepo, cfg.UpdateMirror)
}

// autoCheckUpdateFn 是登录后自动检查更新的实现入口;自动化 UI 测试会替换成空实现,
// 避免测试发起真实网络请求。
var autoCheckUpdateFn = maybeAutoCheckUpdate

// maybeAutoCheckUpdate 登录后按设置静默检查一次更新:有新版才弹提示,其余情况只记诊断。
// 只在本机显式配置了更新源时触发(loadClientConfig 会把内置仓库写入 cfg),避免测试/离线环境发起请求。
func maybeAutoCheckUpdate(g *gui) {
	g.mu.Lock()
	cfg := g.cfg
	g.mu.Unlock()
	if !cfg.UpdateAutoCheck {
		return
	}
	if strings.TrimSpace(cfg.UpdateURL) == "" && strings.TrimSpace(cfg.UpdateGitHubRepo) == "" {
		return
	}
	src, err := parseUpdateSource(cfg)
	if err != nil {
		return
	}
	go func() {
		hc := &http.Client{Timeout: 20 * time.Second}
		res, err := updater.CheckSource(context.Background(), hc, src, "stable", buildinfo.Version, runtime.GOOS, runtime.GOARCH)
		if err != nil || !res.Available {
			return
		}
		fyne.Do(func() {
			g.diag.add("自动检查到新版本 " + res.Latest)
			showUpdateAvailable(g, src, res)
		})
	}()
}

// startUpdateCheck 在后台拉取更新清单并更新状态胶囊;结果用对话框呈现。
func startUpdateCheck(g *gui, src updater.Source, channel string, chip *canvas.Text, btn *widget.Button) {
	btn.Disable()
	btn.SetText("检查中…")
	go func() {
		hc := &http.Client{Timeout: 20 * time.Second}
		res, err := updater.CheckSource(context.Background(), hc, src, channel, buildinfo.Version, runtime.GOOS, runtime.GOARCH)
		fyne.Do(func() {
			btn.Enable()
			btn.SetText("检查更新")
			if err != nil {
				chip.Text = "检查失败"
				chip.Color = colError
				chip.Refresh()
				dialog.ShowError(err, g.win)
				return
			}
			if !res.Available {
				chip.Text = "已是最新"
				chip.Color = colSuccess
				chip.Refresh()
				dialog.ShowInformation("软件更新", "已是最新版本(当前 "+res.Current+")。", g.win)
				return
			}
			chip.Text = "可更新 " + res.Latest
			chip.Color = colWarning
			chip.Refresh()
			showUpdateAvailable(g, src, res)
		})
	}()
}

// showUpdateAvailable 展示新版本说明与「立即更新 / 稍后」。
func showUpdateAvailable(g *gui, src updater.Source, res *updater.Result) {
	notes := strings.TrimSpace(res.Notes)
	if notes == "" {
		notes = "(无更新说明)"
	}
	msg := widget.NewLabel("发现新版本 " + res.Latest + "(当前 " + res.Current + ")\n\n" + notes)
	msg.Wrapping = fyne.TextWrapWord
	hint := widget.NewLabel("安装包下载并校验后会调用系统安装程序完成覆盖安装;当前安装包未签名,系统可能提示确认。")
	hint.Wrapping = fyne.TextWrapWord
	hint.Importance = widget.LowImportance
	content := container.NewVBox(msg, hint)
	d := dialog.NewCustom("软件更新", "稍后", content, g.win)
	install := widget.NewButton("立即更新", func() {
		d.Hide()
		if n := activeChannels(g); n > 0 {
			dialog.ShowConfirm("有通道正在使用",
				fmt.Sprintf("当前有 %d 条通道在使用。更新会关闭程序,建议先全部停止再安装。仍要继续?", n),
				func(ok bool) {
					if ok {
						downloadAndInstall(g, src, res)
					}
				}, g.win)
			return
		}
		downloadAndInstall(g, src, res)
	})
	install.Importance = widget.HighImportance
	d.SetButtons([]fyne.CanvasObject{widget.NewButton("稍后", func() { d.Hide() }), install})
	d.Resize(fyne.NewSize(540, 340))
	d.Show()
}

// activeChannels 统计当前处于监听(已连接)的通道数。
func activeChannels(g *gui) int {
	if g.client == nil {
		return 0
	}
	n := 0
	for _, ch := range g.client.Channels() {
		if ch != nil && ch.Listening {
			n++
		}
	}
	return n
}

// downloadAndInstall 下载安装包到临时目录,校验后用系统安装器打开。
func downloadAndInstall(g *gui, src updater.Source, res *updater.Result) {
	dir, err := os.MkdirTemp("", "zz-update-*")
	if err != nil {
		dialog.ShowError(err, g.win)
		return
	}
	prog := dialog.NewCustomWithoutButtons("正在下载更新", widget.NewLabel("正在下载并校验安装包,请稍候…"), g.win)
	prog.Show()
	go func() {
		hc := &http.Client{Timeout: 30 * time.Minute}
		path, err := updater.DownloadSource(context.Background(), hc, src, res.File, dir)
		fyne.Do(func() {
			prog.Hide()
			if err != nil {
				dialog.ShowError(err, g.win)
				return
			}
			if err := updater.Launch(path); err != nil {
				dialog.ShowError(err, g.win)
				return
			}
			g.diag.add("已下载更新 " + res.Latest + ",调用系统安装程序")
			dialog.ShowInformation("软件更新", "安装包已就绪,请按系统提示完成安装。安装完成后重新打开 ZZ。", g.win)
		})
	}()
}
