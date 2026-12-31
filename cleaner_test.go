package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path string, content []byte, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

func scanOpts(root string, now time.Time) ScanOptions {
	return ScanOptions{Root: root, LargeThreshold: 1 << 20, OldDays: 180, Now: now}
}

func TestScanDuplicatesLargeInstaller(t *testing.T) {
	now := time.Date(2026, 12, 30, 13, 0, 0, 0, time.Local)
	root := filepath.Join(t.TempDir(), "下载 文件夹")
	photo := bytes.Repeat([]byte("photo-data-"), 1000)
	// 三份内容完全相同的照片（中文和空格路径），原件最早。
	writeFile(t, filepath.Join(root, "照片", "全家福.jpg"), photo, now.AddDate(0, -6, 0))
	writeFile(t, filepath.Join(root, "照片 副本", "全家福 (1).jpg"), photo, now.AddDate(0, -1, 0))
	writeFile(t, filepath.Join(root, "微信图片", "全家福.jpg"), photo, now.AddDate(0, 0, -3))
	// 大小相同但内容不同，不能误判为重复。
	other := bytes.Repeat([]byte("photo-datX-"), 1000)
	writeFile(t, filepath.Join(root, "照片", "另一张.jpg"), other, now.AddDate(0, -2, 0))
	// 大文件（2MB，阈值 1MB）。
	big := filepath.Join(root, "视频", "录像.mp4")
	writeFile(t, big, []byte("x"), now)
	if err := os.Truncate(big, 2<<20); err != nil {
		t.Fatal(err)
	}
	// 旧安装包（200 天前）和新安装包（今天）。
	writeFile(t, filepath.Join(root, "旧软件.zip"), []byte("old-zip"), now.AddDate(0, 0, -200))
	writeFile(t, filepath.Join(root, "新软件.exe"), []byte("new-exe"), now)
	// 符号链接、回收站目录、待删目录里的副本都应跳过。
	_ = os.Symlink(filepath.Join(root, "照片", "全家福.jpg"), filepath.Join(root, "链接.jpg"))
	writeFile(t, filepath.Join(root, "$RECYCLE.BIN", "全家福.jpg"), photo, now)
	writeFile(t, filepath.Join(root, TrashDirName, "全家福.jpg"), photo, now)

	res, err := Scan(context.Background(), scanOpts(root, now), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Cancelled {
		t.Fatal("不应取消")
	}
	if res.DupGroups != 1 {
		t.Fatalf("重复组应为 1，实际 %d（items=%+v）", res.DupGroups, res.Items)
	}
	var dups []Item
	for _, it := range res.Items {
		if it.DupGroup > 0 {
			dups = append(dups, it)
		}
		if it.Name == "另一张.jpg" && it.DupGroup > 0 {
			t.Fatal("同大小不同内容被误判为重复")
		}
		if it.Name == "链接.jpg" {
			t.Fatal("符号链接不应出现在清单里")
		}
	}
	if len(dups) != 3 {
		t.Fatalf("重复文件应为 3 份，实际 %d", len(dups))
	}
	keeps, checked := 0, 0
	for _, it := range dups {
		if it.Keep {
			keeps++
			if it.Checked {
				t.Fatal("保留份不应默认勾选")
			}
			if !strings.HasSuffix(it.Rel, filepath.Join("照片", "全家福.jpg")) {
				t.Fatalf("应保留最早的原件，实际保留 %s", it.Rel)
			}
		}
		if it.Checked {
			checked++
		}
	}
	if keeps != 1 || checked != 2 {
		t.Fatalf("应保留 1 份、默认勾选 2 份，实际 keep=%d checked=%d", keeps, checked)
	}
	if res.DupExtraBytes != int64(len(photo))*2 {
		t.Fatalf("重复可腾出应为 %d，实际 %d", len(photo)*2, res.DupExtraBytes)
	}
	if res.LargeCount != 1 {
		t.Fatalf("大文件应为 1，实际 %d", res.LargeCount)
	}
	if res.InstallerCount != 1 {
		t.Fatalf("旧安装包应为 1（只有 200 天前的 zip），实际 %d", res.InstallerCount)
	}
	for _, it := range res.Items {
		if it.Name == "新软件.exe" {
			t.Fatal("新安装包不应出现在清单里")
		}
		if (it.Name == "录像.mp4" || it.Name == "旧软件.zip") && it.Checked {
			t.Fatalf("大文件/旧安装包不应默认勾选：%s", it.Name)
		}
	}
	if res.Stats.Skipped < 3 {
		t.Fatalf("应跳过链接/回收站/待删至少 3 处，实际 %d", res.Stats.Skipped)
	}
}

func TestMoveAndRestore(t *testing.T) {
	now := time.Date(2026, 12, 30, 13, 30, 0, 0, time.Local)
	base := t.TempDir()
	root := filepath.Join(base, "桌面 文件")
	pointer := filepath.Join(base, "config", "last-move.json")
	content := []byte(strings.Repeat("重要照片", 500))
	writeFile(t, filepath.Join(root, "a", "图.jpg"), content, now.AddDate(0, -3, 0))
	writeFile(t, filepath.Join(root, "b", "图.jpg"), content, now.AddDate(0, -1, 0))

	res, err := Scan(context.Background(), scanOpts(root, now), nil)
	if err != nil {
		t.Fatal(err)
	}
	var chosen []Item
	for _, it := range res.Items {
		if it.Checked {
			chosen = append(chosen, it)
		}
	}
	if len(chosen) != 1 {
		t.Fatalf("应勾选 1 份，实际 %d", len(chosen))
	}
	report, err := MoveToTrash(root, chosen, now, pointer)
	if err != nil {
		t.Fatal(err)
	}
	if report.MovedCount != 1 || len(report.Failed) != 0 {
		t.Fatalf("移动结果不对：%+v", report)
	}
	// 原位置消失，保留份还在，待删里内容一致，恢复清单存在。
	if _, err := os.Stat(chosen[0].path); !os.IsNotExist(err) {
		t.Fatal("移动后原位置应消失")
	}
	if _, err := os.Stat(filepath.Join(root, "a", "图.jpg")); err != nil {
		t.Fatal("保留份不应被动")
	}
	manifest, err := readManifest(report.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Entries) != 1 || manifest.Entries[0].Status != "moved" {
		t.Fatalf("恢复清单不对：%+v", manifest)
	}
	movedContent, err := os.ReadFile(manifest.Entries[0].Moved)
	if err != nil || !bytes.Equal(movedContent, content) {
		t.Fatalf("待删里内容应与原文件一致，err=%v", err)
	}
	if !strings.Contains(manifest.Entries[0].Moved, TrashDirName) {
		t.Fatalf("应移到待删文件夹里：%s", manifest.Entries[0].Moved)
	}
	summary := SummarizeLastMove(pointer)
	if !summary.HasRecord || summary.MovedCount != 1 {
		t.Fatalf("上次移动汇总不对：%+v", summary)
	}

	restore, err := RestoreLast(pointer)
	if err != nil {
		t.Fatal(err)
	}
	if restore.RestoredCount != 1 || restore.Remaining != 0 || len(restore.Failed) != 0 {
		t.Fatalf("恢复结果不对：%+v", restore)
	}
	back, err := os.ReadFile(chosen[0].path)
	if err != nil || !bytes.Equal(back, content) {
		t.Fatalf("恢复后应回到原位且内容一致，err=%v", err)
	}
	if s := SummarizeLastMove(pointer); s.MovedCount != 0 {
		t.Fatalf("恢复后可恢复数应为 0，实际 %d", s.MovedCount)
	}
}

func TestMoveTwiceSameNameNoOverwrite(t *testing.T) {
	now := time.Date(2026, 12, 30, 13, 30, 0, 0, time.Local)
	base := t.TempDir()
	root := filepath.Join(base, "下载")
	pointer := filepath.Join(base, "last-move.json")
	content := []byte(strings.Repeat("dup", 1000))

	moveOnce := func() {
		writeFile(t, filepath.Join(root, "原件.txt"), content, now.AddDate(0, -2, 0))
		writeFile(t, filepath.Join(root, "副本.txt"), content, now.AddDate(0, -1, 0))
		res, err := Scan(context.Background(), scanOpts(root, now), nil)
		if err != nil {
			t.Fatal(err)
		}
		var chosen []Item
		for _, it := range res.Items {
			if it.Checked {
				chosen = append(chosen, it)
			}
		}
		if len(chosen) != 1 {
			t.Fatalf("应勾选 1 份，实际 %d", len(chosen))
		}
		rep, err := MoveToTrash(root, chosen, now, pointer) // 同一分钟、同一相对路径
		if err != nil {
			t.Fatal(err)
		}
		if rep.MovedCount != 1 {
			t.Fatalf("移动失败：%+v", rep)
		}
	}
	moveOnce()
	moveOnce() // 第二次同名同路径，不能覆盖第一次移走的那份

	var trashCopies int
	err := filepath.Walk(filepath.Join(root, TrashDirName), func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && info.Name() == "副本.txt" {
			data, rerr := os.ReadFile(path)
			if rerr != nil || !bytes.Equal(data, content) {
				t.Fatalf("待删副本内容不对：%s", path)
			}
			trashCopies++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if trashCopies != 2 {
		t.Fatalf("待删里应有 2 份同名副本（不覆盖），实际 %d", trashCopies)
	}
	// uniquePath 本身也验一下。
	p := filepath.Join(root, "原件.txt")
	if got := uniquePath(p); got == p || !strings.Contains(got, "(2)") {
		t.Fatalf("uniquePath 应生成带序号的新名，实际 %s", got)
	}
}

func TestRestoreConflictNoOverwrite(t *testing.T) {
	now := time.Date(2026, 12, 30, 13, 30, 0, 0, time.Local)
	base := t.TempDir()
	root := filepath.Join(base, "下载")
	pointer := filepath.Join(base, "last-move.json")
	content := []byte(strings.Repeat("same", 500))
	writeFile(t, filepath.Join(root, "原件.txt"), content, now.AddDate(0, -2, 0))
	writeFile(t, filepath.Join(root, "副本.txt"), content, now.AddDate(0, -1, 0))
	res, err := Scan(context.Background(), scanOpts(root, now), nil)
	if err != nil {
		t.Fatal(err)
	}
	var chosen []Item
	for _, it := range res.Items {
		if it.Checked {
			chosen = append(chosen, it)
		}
	}
	if _, err := MoveToTrash(root, chosen, now, pointer); err != nil {
		t.Fatal(err)
	}
	// 原位被新文件占了，恢复时不能覆盖它。
	writeFile(t, filepath.Join(root, "副本.txt"), []byte("新文件"), now)
	restore, err := RestoreLast(pointer)
	if err != nil {
		t.Fatal(err)
	}
	if restore.RestoredCount != 0 || len(restore.Failed) != 1 || restore.Remaining != 1 {
		t.Fatalf("冲突时应恢复失败并留在待删：%+v", restore)
	}
	data, _ := os.ReadFile(filepath.Join(root, "副本.txt"))
	if string(data) != "新文件" {
		t.Fatal("原位新文件被覆盖了")
	}
}

func TestMoveFailureKeepsFile(t *testing.T) {
	now := time.Date(2026, 12, 30, 13, 30, 0, 0, time.Local)
	base := t.TempDir()
	root := filepath.Join(base, "下载")
	pointer := filepath.Join(base, "last-move.json")
	content := []byte(strings.Repeat("locked", 500))
	writeFile(t, filepath.Join(root, "原件.txt"), content, now.AddDate(0, -3, 0))
	writeFile(t, filepath.Join(root, "被占用.txt"), content, now.AddDate(0, -2, 0))
	writeFile(t, filepath.Join(root, "正常副本.txt"), content, now.AddDate(0, -1, 0))
	res, err := Scan(context.Background(), scanOpts(root, now), nil)
	if err != nil {
		t.Fatal(err)
	}
	var chosen []Item
	for _, it := range res.Items {
		if it.Checked {
			chosen = append(chosen, it)
		}
	}
	if len(chosen) != 2 {
		t.Fatalf("应勾选 2 份，实际 %d", len(chosen))
	}
	// 模拟「被占用.txt」正被别的软件打开，移动失败。
	origRename := renameFile
	renameFile = func(oldpath, newpath string) error {
		if strings.HasSuffix(oldpath, "被占用.txt") {
			return fmt.Errorf("文件正在被使用")
		}
		return origRename(oldpath, newpath)
	}
	defer func() { renameFile = origRename }()

	report, err := MoveToTrash(root, chosen, now, pointer)
	if err != nil {
		t.Fatal(err)
	}
	if report.MovedCount != 1 || len(report.Failed) != 1 {
		t.Fatalf("应成功 1 个、失败 1 个：%+v", report)
	}
	if _, err := os.Stat(filepath.Join(root, "被占用.txt")); err != nil {
		t.Fatal("移动失败的文件必须还在原地，不能丢")
	}
	if _, err := os.Stat(filepath.Join(root, "正常副本.txt")); !os.IsNotExist(err) {
		t.Fatal("正常副本应已移走")
	}
	if _, err := os.Stat(filepath.Join(root, "原件.txt")); err != nil {
		t.Fatal("原件不应被动")
	}
}

func TestMoveRejectsChangedFile(t *testing.T) {
	now := time.Date(2026, 12, 30, 13, 30, 0, 0, time.Local)
	base := t.TempDir()
	root := filepath.Join(base, "下载")
	content := []byte(strings.Repeat("chg", 500))
	writeFile(t, filepath.Join(root, "原件.txt"), content, now.AddDate(0, -2, 0))
	writeFile(t, filepath.Join(root, "副本.txt"), content, now.AddDate(0, -1, 0))
	res, err := Scan(context.Background(), scanOpts(root, now), nil)
	if err != nil {
		t.Fatal(err)
	}
	var chosen []Item
	for _, it := range res.Items {
		if it.Checked {
			chosen = append(chosen, it)
		}
	}
	// 扫描后文件被改动，移动必须拒绝且文件留在原地。
	writeFile(t, filepath.Join(root, "副本.txt"), []byte("改过了"), now)
	if _, err := MoveToTrash(root, chosen, now, filepath.Join(base, "p.json")); err == nil {
		t.Fatal("文件已改动时应拒绝移动")
	}
	if _, err := os.Stat(filepath.Join(root, "副本.txt")); err != nil {
		t.Fatal("文件应还在原地")
	}
}

func TestCancelScan(t *testing.T) {
	now := time.Now()
	root := filepath.Join(t.TempDir(), "很多文件")
	for i := 0; i < 400; i++ {
		writeFile(t, filepath.Join(root, fmt.Sprintf("f%03d.txt", i)), []byte("same-size-content"), now)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res, err := Scan(ctx, scanOpts(root, now), func(p Progress) { cancel() })
	if err != nil {
		t.Fatal(err)
	}
	if !res.Cancelled {
		t.Fatal("取消后结果应标记 Cancelled")
	}
}

func TestValidateRootAndSystemPath(t *testing.T) {
	if _, err := ValidateRoot(string(filepath.Separator)); err == nil {
		t.Fatal("整个磁盘根目录应拒绝")
	}
	if _, err := ValidateRoot(filepath.Join(t.TempDir(), "不存在")); err == nil {
		t.Fatal("不存在的文件夹应拒绝")
	}
	f := filepath.Join(t.TempDir(), "文件.txt")
	writeFile(t, f, []byte("x"), time.Now())
	if _, err := ValidateRoot(f); err == nil {
		t.Fatal("文件不是文件夹应拒绝")
	}
	trash := filepath.Join(t.TempDir(), TrashDirName)
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateRoot(trash); err == nil {
		t.Fatal("待删文件夹本身应拒绝扫描")
	}
	if !isSystemPath(`C:\Windows\System32`) || !isSystemPath(`C:\Program Files\App`) ||
		!isSystemPath(`D:\$RECYCLE.BIN\abc`) || !isSystemPath(`C:\ProgramData\X`) {
		t.Fatal("系统目录应识别")
	}
	if isSystemPath(`D:\照片\windows备份`) || isSystemPath(`C:\Users\liu\Downloads`) {
		t.Fatal("普通用户文件夹不应误判为系统目录")
	}
}

func TestServerFlow(t *testing.T) {
	now := time.Now()
	base := t.TempDir()
	root := filepath.Join(base, "下载")
	content := []byte(strings.Repeat("api", 1000))
	writeFile(t, filepath.Join(root, "原件.txt"), content, now.AddDate(0, -2, 0))
	writeFile(t, filepath.Join(root, "副本.txt"), content, now.AddDate(0, -1, 0))

	a := &app{token: "test-token", pointerPath: filepath.Join(base, "last-move.json")}
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	call := func(method, path string, body any, token string) (int, map[string]any) {
		var reader *bytes.Reader
		if body != nil {
			data, _ := json.Marshal(body)
			reader = bytes.NewReader(data)
		} else {
			reader = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, srv.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("X-Cleaner-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 没令牌调不动。
	if code, _ := call("GET", "/api/state", nil, ""); code != http.StatusForbidden {
		t.Fatalf("无令牌应 403，实际 %d", code)
	}
	// 恶意 Host 被挡。
	req, _ := http.NewRequest("GET", srv.URL+"/api/state", nil)
	req.Host = "evil.example.com"
	req.Header.Set("X-Cleaner-Token", "test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("外部 Host 应 403，实际 %d", resp.StatusCode)
	}

	code, scanResp := call("POST", "/api/scan", map[string]any{"path": root, "largeMB": 100, "oldDays": 180}, "test-token")
	if code != http.StatusOK {
		t.Fatalf("扫描启动失败 %d：%v", code, scanResp)
	}
	scanID := int(scanResp["scanId"].(float64))
	var status map[string]any
	for i := 0; i < 100; i++ {
		_, status = call("GET", "/api/scan/status", nil, "test-token")
		if status["result"] != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	result, ok := status["result"].(map[string]any)
	if !ok {
		t.Fatalf("扫描没出结果：%v", status)
	}
	items := result["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("清单应有 2 项，实际 %d", len(items))
	}
	var allIDs, checkedIDs []string
	for _, raw := range items {
		it := raw.(map[string]any)
		allIDs = append(allIDs, it["id"].(string))
		if it["checked"] == true {
			checkedIDs = append(checkedIDs, it["id"].(string))
		}
	}
	// 全部勾选同一组重复文件必须被拦下。
	if code, resp := call("POST", "/api/move", map[string]any{"scanId": scanID, "ids": allIDs}, "test-token"); code != http.StatusBadRequest {
		t.Fatalf("全组移走应被拒绝，实际 %d：%v", code, resp)
	}
	// 只移勾选的副本可以。
	code, moveResp := call("POST", "/api/move", map[string]any{"scanId": scanID, "ids": checkedIDs}, "test-token")
	if code != http.StatusOK {
		t.Fatalf("移动失败 %d：%v", code, moveResp)
	}
	if _, err := os.Stat(filepath.Join(root, "副本.txt")); !os.IsNotExist(err) {
		t.Fatal("副本应已移走")
	}
	// 旧清单不能再用。
	if code, _ := call("POST", "/api/move", map[string]any{"scanId": scanID, "ids": checkedIDs}, "test-token"); code != http.StatusConflict {
		t.Fatalf("旧清单应 409，实际 %d", code)
	}
	// 恢复回来。
	code, restoreResp := call("POST", "/api/restore", map[string]any{}, "test-token")
	if code != http.StatusOK {
		t.Fatalf("恢复失败 %d：%v", code, restoreResp)
	}
	if _, err := os.Stat(filepath.Join(root, "副本.txt")); err != nil {
		t.Fatal("恢复后副本应回到原位")
	}
}

func TestDupAutoCheckRules(t *testing.T) {
	now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.Local)
	root := filepath.Join(t.TempDir(), "文档")
	photo := bytes.Repeat([]byte("photo-"), 1000)
	// 同一文件夹里的普通照片重复：多余份默认勾选。
	writeFile(t, filepath.Join(root, "照片", "a.jpg"), photo, now.AddDate(0, -6, 0))
	writeFile(t, filepath.Join(root, "照片", "a副本.jpg"), photo, now.AddDate(0, -1, 0))
	// 普通照片跨文件夹重复（照片/微信图片）：仍默认勾选，不误伤。
	photo2 := bytes.Repeat([]byte("photo2-"), 1000)
	writeFile(t, filepath.Join(root, "照片", "b.jpg"), photo2, now.AddDate(0, -6, 0))
	writeFile(t, filepath.Join(root, "微信图片", "b.jpg"), photo2, now.AddDate(0, -1, 0))
	// 非普通文件跨子目录重复：不自动勾选。
	blob := bytes.Repeat([]byte("blob-"), 1000)
	writeFile(t, filepath.Join(root, "甲文件夹", "data.xyz"), blob, now.AddDate(0, -6, 0))
	writeFile(t, filepath.Join(root, "乙文件夹", "data.xyz"), blob, now.AddDate(0, -1, 0))
	// 软件内部 dll 跨软件文件夹重复：不自动勾选。
	dll := bytes.Repeat([]byte("dll-"), 1000)
	writeFile(t, filepath.Join(root, "MusicFree", "libvips-42.dll"), dll, now.AddDate(0, -6, 0))
	writeFile(t, filepath.Join(root, "OtherApp", "libvips-42.dll"), dll, now.AddDate(0, -1, 0))
	// 软件文件夹里的图片（同文件夹里有 exe）：疑似软件自己的文件，不自动勾选。
	icon := bytes.Repeat([]byte("icon-"), 1000)
	writeFile(t, filepath.Join(root, "MusicFree", "MusicFree.exe"), []byte("exe"), now)
	writeFile(t, filepath.Join(root, "MusicFree", "logo.png"), icon, now.AddDate(0, -6, 0))
	writeFile(t, filepath.Join(root, "OtherApp", "OtherApp.exe"), []byte("exe2"), now)
	writeFile(t, filepath.Join(root, "OtherApp", "logo.png"), icon, now.AddDate(0, -1, 0))

	res, err := Scan(context.Background(), scanOpts(root, now), nil)
	if err != nil {
		t.Fatal(err)
	}
	byRel := map[string]Item{}
	for _, it := range res.Items {
		byRel[it.Rel] = it
	}
	check := func(rel string, wantChecked, wantNoAuto bool) {
		it, ok := byRel[rel]
		if !ok {
			t.Fatalf("清单里没有 %s（items=%+v）", rel, res.Items)
		}
		if it.Checked != wantChecked || it.NoAutoCheck != wantNoAuto {
			t.Fatalf("%s checked=%v noAuto=%v，期望 checked=%v noAuto=%v（note=%s）",
				rel, it.Checked, it.NoAutoCheck, wantChecked, wantNoAuto, it.DupNote)
		}
		if wantNoAuto && it.DupNote == "" {
			t.Fatalf("%s 不自动勾选应说明原因", rel)
		}
	}
	check(filepath.Join("照片", "a.jpg"), false, false)  // 保留份
	check(filepath.Join("照片", "a副本.jpg"), true, false) // 同目录普通重复默认勾
	check(filepath.Join("微信图片", "b.jpg"), true, false) // 普通照片跨文件夹仍默认勾
	check(filepath.Join("甲文件夹", "data.xyz"), false, true)
	check(filepath.Join("乙文件夹", "data.xyz"), false, true) // 跨子目录非普通文件不勾
	check(filepath.Join("MusicFree", "libvips-42.dll"), false, true)
	check(filepath.Join("OtherApp", "libvips-42.dll"), false, true) // dll 跨软件文件夹不勾
	check(filepath.Join("MusicFree", "logo.png"), false, true)
	check(filepath.Join("OtherApp", "logo.png"), false, true) // 软件文件夹里的图片不勾
	if res.DupNoAutoGroups != 3 {
		t.Fatalf("不自动勾选组应为 3，实际 %d", res.DupNoAutoGroups)
	}
	if res.DupAutoBytes != int64(len(photo))+int64(len(photo2)) {
		t.Fatalf("已自动勾选大小不对：%d", res.DupAutoBytes)
	}
}

func TestFriendlyErrChinese(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("open C:\\x\\karing.lock: The process cannot access the file because it is being used by another process."), "占用"},
		{fmt.Errorf("open x: Access is denied."), "没有权限"},
		{fmt.Errorf("some totally unknown english failure"), "读不了"},
	}
	for _, c := range cases {
		got := friendlyErr(c.err)
		if !strings.Contains(got, c.want) {
			t.Fatalf("friendlyErr(%v) = %q，应包含 %q", c.err, got, c.want)
		}
		for _, r := range got {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				t.Fatalf("friendlyErr 不应透传英文原文：%q", got)
			}
		}
	}
}

func TestPanelResetOnFolderChange(t *testing.T) {
	html := string(panelHTML)
	for _, want := range []string{
		"function resetScanView",
		"还没扫描",
		`$("progressBar").style.width = "0%"`,
		`$("pathInput").addEventListener("input"`,
		"!it.keep && !it.noAutoCheck",
		"不自动勾选",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("面板缺少 %q", want)
		}
	}
	// 快捷标签、浏览选新文件夹都必须走 resetScanView。
	if strings.Count(html, "resetScanView(") < 4 {
		t.Fatal("快捷标签/浏览/改路径/移动恢复后都应清零旧进度和旧清单")
	}
}
