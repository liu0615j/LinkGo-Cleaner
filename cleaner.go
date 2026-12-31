package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// TrashDirName 是移动目标文件夹名，建在用户所选文件夹里面。
// 本软件永远不直接删除文件：勾选的文件只移到这里，用户确认不要了
// 再自己删掉这个文件夹，才真正腾出空间；删之前随时可以恢复。
const TrashDirName = "链行待删"

const (
	CategoryDuplicate = "duplicate"
	CategoryLarge     = "large"
	CategoryInstaller = "installer"
)

// installerExts 是「旧安装包和压缩包」认的后缀（小写，带点）。
var installerExts = map[string]bool{
	".exe": true, ".msi": true, ".zip": true, ".rar": true, ".7z": true,
	".iso": true, ".apk": true, ".cab": true, ".dmg": true, ".pkg": true,
}

// appInternalExts 是程序/组件类后缀：这类文件内容相同也多半是每个软件
// 自己要一份，永远不自动勾选，移走软件可能打不开。
var appInternalExts = map[string]bool{
	".dll": true, ".exe": true, ".so": true, ".dylib": true, ".node": true,
	".pak": true, ".dat": true, ".bin": true, ".jar": true, ".class": true,
	".ocx": true, ".sys": true, ".drv": true,
}

// ordinaryExts 是普通用户文件（照片/视频/文档/音频）：这类重复就算分布在
// 不同文件夹（例如照片和微信图片里各一份），多半也是真多余，可以自动勾选。
var ordinaryExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".bmp": true,
	".webp": true, ".heic": true, ".heif": true, ".tif": true, ".tiff": true,
	".mp4": true, ".mov": true, ".mkv": true, ".avi": true, ".wmv": true,
	".mp3": true, ".wav": true, ".flac": true, ".m4a": true, ".aac": true,
	".pdf": true, ".doc": true, ".docx": true, ".xls": true, ".xlsx": true,
	".ppt": true, ".pptx": true, ".txt": true, ".md": true, ".csv": true,
}

// appDirSegments 是疑似软件内部目录名。
var appDirSegments = map[string]bool{
	"portable": true, "app": true, "bin": true, "lib": true, "libs": true,
	"resources": true, "node_modules": true, "plugins": true, "plugin": true,
	"runtime": true, "vendor": true, ".git": true, "cache": true,
}

// renameFile 单独抽出来，方便测试模拟文件被占用时移动失败。
var renameFile = os.Rename

type ScanOptions struct {
	Root           string
	LargeThreshold int64 // 大文件阈值（字节），>= 阈值算大文件
	OldDays        int   // 安装包/压缩包超过多少天算旧
	Now            time.Time
}

type Item struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Rel         string    `json:"rel"` // 相对所选文件夹的路径
	Dir         string    `json:"dir"` // 所在位置（相对路径，根目录为「所选文件夹里」）
	Size        int64     `json:"size"`
	ModTime     time.Time `json:"modTime"`
	Categories  []string  `json:"categories"`
	DupGroup    int       `json:"dupGroup"`    // 0 = 不是重复文件；>0 = 重复组编号
	Keep        bool      `json:"keep"`        // 重复组里建议保留的那一份
	Checked     bool      `json:"checked"`     // 默认是否勾选（只有普通重复的多余份默认勾选）
	NoAutoCheck bool      `json:"noAutoCheck"` // 疑似软件自己的文件/跨文件夹重复，不自动勾选
	DupNote     string    `json:"dupNote"`     // 不自动勾选的原因（面板显示）

	path string // 绝对路径，不发给面板
}

type ScanError struct {
	Path string `json:"path"`
	Msg  string `json:"msg"`
}

type ScanStats struct {
	FilesScanned int   `json:"filesScanned"`
	DirsScanned  int   `json:"dirsScanned"`
	Skipped      int   `json:"skipped"` // 跳过的系统目录/链接/待删文件夹数量
	TotalBytes   int64 `json:"totalBytes"`
}

type ScanResult struct {
	Root      string      `json:"root"`
	Items     []Item      `json:"items"`
	Errors    []ScanError `json:"errors"`
	Stats     ScanStats   `json:"stats"`
	Cancelled bool        `json:"cancelled"`
	// 分类汇总（面板显示用）
	DupGroups       int   `json:"dupGroups"`
	DupExtraBytes   int64 `json:"dupExtraBytes"`   // 重复多余份合计大小
	DupAutoBytes    int64 `json:"dupAutoBytes"`    // 已自动勾选的多余份合计大小
	DupNoAutoGroups int   `json:"dupNoAutoGroups"` // 不自动勾选的重复组数
	LargeCount      int   `json:"largeCount"`
	LargeBytes      int64 `json:"largeBytes"`
	InstallerCount  int   `json:"installerCount"`
	InstallerBytes  int64 `json:"installerBytes"`
}

type Progress struct {
	Phase     string `json:"phase"` // walking / hashing / done / cancelled
	Files     int    `json:"files"`
	Dirs      int    `json:"dirs"`
	Bytes     int64  `json:"bytes"`
	Current   string `json:"current"`
	Hashed    int    `json:"hashed"`
	HashTotal int    `json:"hashTotal"`
}

type fileEntry struct {
	path string
	rel  string
	size int64
	mod  time.Time
}

// ValidateRoot 校验用户选的文件夹能不能扫。
func ValidateRoot(root string) (string, error) {
	root = strings.TrimSpace(strings.Trim(root, `"`))
	if root == "" {
		return "", fmt.Errorf("还没选文件夹")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("这个路径看不懂：%s", root)
	}
	abs = filepath.Clean(abs)
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("找不到这个文件夹：%s", abs)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("这不是文件夹：%s", abs)
	}
	if filepath.Dir(abs) == abs {
		return "", fmt.Errorf("不能扫整个磁盘，请选「下载」「桌面」这样的具体文件夹")
	}
	if filepath.Base(abs) == TrashDirName {
		return "", fmt.Errorf("「%s」是待删文件夹，不用扫它", TrashDirName)
	}
	if isSystemPath(abs) {
		return "", fmt.Errorf("这是系统文件夹，为安全起见不扫描：%s", abs)
	}
	return abs, nil
}

// isSystemPath 判断是不是系统目录（Windows 为主，路径分隔符两种都认）。
func isSystemPath(p string) bool {
	norm := strings.ToLower(strings.ReplaceAll(p, "/", `\`))
	segments := strings.Split(norm, `\`)
	for _, seg := range segments {
		switch seg {
		case "$recycle.bin", "system volume information", "config.msi":
			return true
		}
	}
	// 盘符根下的系统目录：C:\Windows、C:\Program Files 等
	if len(segments) >= 2 && len(segments[0]) == 2 && segments[0][1] == ':' {
		switch segments[1] {
		case "windows", "program files", "program files (x86)", "programdata", "recovery":
			return true
		}
	}
	return false
}

func isLinkOrIrregular(mode os.FileMode) bool {
	return mode&os.ModeSymlink != 0 || mode&os.ModeIrregular != 0
}

// Scan 递归扫描 root，找出重复文件、大文件、旧安装包/压缩包。
// 只读操作：不移动、不删除任何文件。ctx 取消后返回 Cancelled=true 的结果。
func Scan(ctx context.Context, opts ScanOptions, progress func(Progress)) (*ScanResult, error) {
	root, err := ValidateRoot(opts.Root)
	if err != nil {
		return nil, err
	}
	if opts.LargeThreshold <= 0 {
		opts.LargeThreshold = 100 << 20
	}
	if opts.OldDays <= 0 {
		opts.OldDays = 180
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	res := &ScanResult{Root: root, Items: []Item{}, Errors: []ScanError{}}
	report := func(p Progress) {
		if progress != nil {
			progress(p)
		}
	}

	var entries []fileEntry
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// 无权限等：记下来，跳过这一处，继续扫别处。
			res.Errors = append(res.Errors, ScanError{Path: relOrPath(root, path), Msg: friendlyErr(err)})
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if path == root {
			return nil
		}
		if d.IsDir() {
			if d.Name() == TrashDirName || isSystemPath(path) {
				res.Stats.Skipped++
				return filepath.SkipDir
			}
			if isLinkOrIrregular(d.Type()) {
				res.Stats.Skipped++
				return filepath.SkipDir
			}
			res.Stats.DirsScanned++
			return nil
		}
		if isLinkOrIrregular(d.Type()) {
			res.Stats.Skipped++
			return nil
		}
		info, err := d.Info()
		if err != nil {
			res.Errors = append(res.Errors, ScanError{Path: relOrPath(root, path), Msg: friendlyErr(err)})
			return nil
		}
		if !info.Mode().IsRegular() {
			res.Stats.Skipped++
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		entries = append(entries, fileEntry{path: path, rel: rel, size: info.Size(), mod: info.ModTime()})
		res.Stats.FilesScanned++
		res.Stats.TotalBytes += info.Size()
		if res.Stats.FilesScanned%200 == 0 {
			report(Progress{Phase: "walking", Files: res.Stats.FilesScanned, Dirs: res.Stats.DirsScanned, Bytes: res.Stats.TotalBytes, Current: rel})
		}
		return nil
	})
	if walkErr != nil {
		if ctx.Err() != nil {
			res.Cancelled = true
			report(Progress{Phase: "cancelled", Files: res.Stats.FilesScanned, Dirs: res.Stats.DirsScanned, Bytes: res.Stats.TotalBytes})
			return res, nil
		}
		return nil, fmt.Errorf("%s", friendlyErr(walkErr))
	}
	report(Progress{Phase: "walking", Files: res.Stats.FilesScanned, Dirs: res.Stats.DirsScanned, Bytes: res.Stats.TotalBytes})

	// 顶层子文件夹里只要有程序/组件文件，就当它是某个软件自己的文件夹：
	// 里面的文件（哪怕是图片）都可能是软件要用的，不自动勾选。
	appTopDirs := map[string]bool{}
	for _, e := range entries {
		top := topSegment(e.rel)
		if top == "" {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.path))
		if ext == ".exe" || ext == ".dll" || ext == ".so" || ext == ".dylib" || ext == ".node" {
			appTopDirs[top] = true
		}
	}

	// 重复文件：先按大小分组（空文件不算），同大小的再算哈希确认内容一致。
	bySize := map[int64][]fileEntry{}
	for _, e := range entries {
		if e.size > 0 {
			bySize[e.size] = append(bySize[e.size], e)
		}
	}
	var hashCandidates []fileEntry
	for _, group := range bySize {
		if len(group) > 1 {
			hashCandidates = append(hashCandidates, group...)
		}
	}
	sort.Slice(hashCandidates, func(i, j int) bool { return hashCandidates[i].rel < hashCandidates[j].rel })

	dupGroupOf := map[string]int{} // path -> 组号
	keepOf := map[string]bool{}
	noAutoOf := map[string]bool{}
	dupNoteOf := map[string]string{}
	if len(hashCandidates) > 0 {
		byHash := map[string][]fileEntry{}
		for i, e := range hashCandidates {
			if ctx.Err() != nil {
				res.Cancelled = true
				report(Progress{Phase: "cancelled", Files: res.Stats.FilesScanned, Hashed: i, HashTotal: len(hashCandidates)})
				return res, nil
			}
			report(Progress{Phase: "hashing", Files: res.Stats.FilesScanned, Dirs: res.Stats.DirsScanned, Bytes: res.Stats.TotalBytes, Current: e.rel, Hashed: i, HashTotal: len(hashCandidates)})
			sum, herr := hashFile(ctx, e.path)
			if herr != nil {
				if ctx.Err() != nil {
					res.Cancelled = true
					return res, nil
				}
				res.Errors = append(res.Errors, ScanError{Path: e.rel, Msg: "没法确认是不是重复：" + friendlyErr(herr)})
				continue
			}
			key := fmt.Sprintf("%d:%s", e.size, sum)
			byHash[key] = append(byHash[key], e)
		}
		var groups [][]fileEntry
		for _, g := range byHash {
			if len(g) > 1 {
				groups = append(groups, g)
			}
		}
		// 组按可腾出空间从大到小排，大的先给用户看。
		sort.Slice(groups, func(i, j int) bool {
			bi := groups[i][0].size * int64(len(groups[i])-1)
			bj := groups[j][0].size * int64(len(groups[j])-1)
			if bi != bj {
				return bi > bj
			}
			return groups[i][0].rel < groups[j][0].rel
		})
		for gi, g := range groups {
			keep := pickKeep(g)
			noAuto, note := classifyDupGroup(g, appTopDirs)
			for _, e := range g {
				dupGroupOf[e.path] = gi + 1
				keepOf[e.path] = e.path == keep.path
				noAutoOf[e.path] = noAuto
				dupNoteOf[e.path] = note
			}
			res.DupGroups++
			res.DupExtraBytes += g[0].size * int64(len(g)-1)
			if noAuto {
				res.DupNoAutoGroups++
			} else {
				res.DupAutoBytes += g[0].size * int64(len(g)-1)
			}
		}
	}

	oldBefore := opts.Now.AddDate(0, 0, -opts.OldDays)
	for _, e := range entries {
		var cats []string
		if dupGroupOf[e.path] > 0 {
			cats = append(cats, CategoryDuplicate)
		}
		if e.size >= opts.LargeThreshold {
			cats = append(cats, CategoryLarge)
			res.LargeCount++
			res.LargeBytes += e.size
		}
		ext := strings.ToLower(filepath.Ext(e.path))
		if installerExts[ext] && e.mod.Before(oldBefore) {
			cats = append(cats, CategoryInstaller)
			res.InstallerCount++
			res.InstallerBytes += e.size
		}
		if len(cats) == 0 {
			continue
		}
		dir := filepath.Dir(e.rel)
		if dir == "." {
			dir = "所选文件夹里"
		}
		res.Items = append(res.Items, Item{
			Name:        filepath.Base(e.path),
			Rel:         e.rel,
			Dir:         dir,
			Size:        e.size,
			ModTime:     e.mod,
			Categories:  cats,
			DupGroup:    dupGroupOf[e.path],
			Keep:        keepOf[e.path],
			Checked:     dupGroupOf[e.path] > 0 && !keepOf[e.path] && !noAutoOf[e.path],
			NoAutoCheck: noAutoOf[e.path],
			DupNote:     dupNoteOf[e.path],
			path:        e.path,
		})
	}

	// 排序：重复组排在一起（保留份在组内第一），然后大文件，最后旧安装包。
	sort.SliceStable(res.Items, func(i, j int) bool {
		a, b := res.Items[i], res.Items[j]
		ra, rb := itemRank(a), itemRank(b)
		if ra != rb {
			return ra < rb
		}
		if a.DupGroup > 0 && a.DupGroup == b.DupGroup {
			if a.Keep != b.Keep {
				return a.Keep
			}
			return a.Rel < b.Rel
		}
		if a.DupGroup > 0 && b.DupGroup > 0 && a.DupGroup != b.DupGroup {
			return a.DupGroup < b.DupGroup
		}
		if a.Size != b.Size {
			return a.Size > b.Size
		}
		return a.Rel < b.Rel
	})
	for i := range res.Items {
		res.Items[i].ID = fmt.Sprintf("item-%d", i+1)
	}
	report(Progress{Phase: "done", Files: res.Stats.FilesScanned, Dirs: res.Stats.DirsScanned, Bytes: res.Stats.TotalBytes, Hashed: len(hashCandidates), HashTotal: len(hashCandidates)})
	return res, nil
}

func itemRank(it Item) int {
	for _, c := range it.Categories {
		if c == CategoryDuplicate {
			return 0
		}
	}
	for _, c := range it.Categories {
		if c == CategoryLarge {
			return 1
		}
	}
	return 2
}

// pickKeep 选重复组里建议保留的一份：修改时间最早的（多半是原件），
// 一样早时路径短的优先。
func pickKeep(g []fileEntry) fileEntry {
	best := g[0]
	for _, e := range g[1:] {
		if e.mod.Before(best.mod) ||
			(e.mod.Equal(best.mod) && len(e.rel) < len(best.rel)) ||
			(e.mod.Equal(best.mod) && len(e.rel) == len(best.rel) && e.rel < best.rel) {
			best = e
		}
	}
	return best
}

func hashFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func relOrPath(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

// topSegment 返回相对路径的顶层子文件夹名，文件就在所选文件夹里时返回 ""。
func topSegment(rel string) string {
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 2 {
		return ""
	}
	return parts[0]
}

// classifyDupGroup 判断一组重复文件能不能自动勾选多余份。
// 疑似软件自己的文件（程序/组件、在软件文件夹里、疑似软件内部目录）
// 和分布在不同文件夹的非普通文件，都不自动勾选，只列出来让用户自己确认；
// 同一文件夹里的普通重复、以及照片/文档这类普通文件跨文件夹重复，仍自动勾选。
func classifyDupGroup(g []fileEntry, appTopDirs map[string]bool) (bool, string) {
	dirs := map[string]bool{}
	allOrdinary := true
	for _, e := range g {
		ext := strings.ToLower(filepath.Ext(e.path))
		if appInternalExts[ext] {
			return true, "疑似软件自己的文件（程序或组件），不自动勾选；移走软件可能打不开"
		}
		if !ordinaryExts[ext] {
			allOrdinary = false
		}
		if top := topSegment(e.rel); top != "" && appTopDirs[top] {
			return true, "在软件文件夹「" + top + "」里，疑似软件自己的文件，不自动勾选；移走软件可能打不开"
		}
		parts := strings.Split(filepath.Dir(e.rel), string(filepath.Separator))
		for _, seg := range parts {
			if appDirSegments[strings.ToLower(seg)] {
				return true, "在疑似软件内部目录里，不自动勾选；移走软件可能打不开"
			}
		}
		dirs[filepath.Dir(e.rel)] = true
	}
	if len(dirs) > 1 && !allOrdinary {
		return true, "分布在不同文件夹里，不自动勾选，请自己确认是不是多余的"
	}
	return false, ""
}

// friendlyErr 把系统错误翻成中文大白话，绝不把英文原文显示给用户。
func friendlyErr(err error) string {
	if err == nil {
		return ""
	}
	if os.IsPermission(err) {
		return "没有权限读这个文件，已跳过，没动它"
	}
	if os.IsNotExist(err) {
		return "文件已经不在了，已跳过"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "being used by another process"),
		strings.Contains(msg, "sharing violation"),
		strings.Contains(msg, "locked"),
		strings.Contains(msg, "resource busy"),
		strings.Contains(msg, "text file busy"):
		return "这个文件正被别的软件占用，没扫到，已跳过，没动它"
	case strings.Contains(msg, "access is denied"),
		strings.Contains(msg, "permission denied"),
		strings.Contains(msg, "operation not permitted"):
		return "没有权限读这个文件，已跳过，没动它"
	case strings.Contains(msg, "no such file"),
		strings.Contains(msg, "cannot find the file"),
		strings.Contains(msg, "cannot find the path"):
		return "文件已经不在了，已跳过"
	case strings.Contains(msg, "is a directory"):
		return "这是一个文件夹，不是文件，已跳过"
	case strings.Contains(msg, "file name too long"),
		strings.Contains(msg, "path too long"):
		return "文件名或路径太长，读不了，已跳过，没动它"
	case strings.Contains(msg, "no space left"):
		return "磁盘空间不够了"
	case strings.Contains(msg, "file exists"):
		return "目标位置已经有同名文件，为不覆盖，已跳过"
	}
	return "读不了这个文件（可能正被别的软件占用，或没有权限），已跳过，没动它"
}

// ---- 移动到「链行待删」与恢复 ----

type ManifestEntry struct {
	Original string `json:"original"`
	Moved    string `json:"moved"`
	Rel      string `json:"rel"`
	Size     int64  `json:"size"`
	Status   string `json:"status"` // planned / moved / failed / restored
	Error    string `json:"error,omitempty"`
}

type MoveManifest struct {
	Version   int             `json:"version"`
	Batch     string          `json:"batch"`
	Root      string          `json:"root"`
	TrashDir  string          `json:"trashDir"`
	CreatedAt time.Time       `json:"createdAt"`
	Entries   []ManifestEntry `json:"entries"`
}

type MoveReport struct {
	ManifestPath string          `json:"manifestPath"`
	TrashDir     string          `json:"trashDir"`
	BatchDir     string          `json:"batchDir"`
	MovedCount   int             `json:"movedCount"`
	MovedBytes   int64           `json:"movedBytes"`
	Failed       []ManifestEntry `json:"failed"`
}

type RestoreReport struct {
	RestoredCount int             `json:"restoredCount"`
	RestoredBytes int64           `json:"restoredBytes"`
	Failed        []ManifestEntry `json:"failed"`
	Remaining     int             `json:"remaining"` // 还留在待删里的数量
}

// MoveToTrash 把 items 移到 root/链行待删/<批次>/相对路径，保留相对路径、
// 重名不覆盖（自动加序号）。移动前先写恢复清单，逐个移动、逐个更新清单，
// 单个失败（被占用/无权限）不影响其他文件，原文件留在原地。
// pointerPath 是「上次移动清单位置」记录文件，供面板「恢复上次移动」用。
func MoveToTrash(root string, items []Item, now time.Time, pointerPath string) (*MoveReport, error) {
	root, err := ValidateRoot(root)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("还没勾选要移动的文件")
	}
	// 安全校验：每个文件必须在所选文件夹内、不在待删里、不是系统目录、
	// 扫描后没被改动过（大小和修改时间对得上）。
	for _, it := range items {
		rel, rerr := filepath.Rel(root, it.path)
		if rerr != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
			return nil, fmt.Errorf("文件不在所选文件夹里，已取消移动：%s", it.Rel)
		}
		first := strings.Split(rel, string(filepath.Separator))[0]
		if first == TrashDirName {
			return nil, fmt.Errorf("不能移动「%s」里的文件：%s", TrashDirName, it.Rel)
		}
		if isSystemPath(it.path) {
			return nil, fmt.Errorf("系统目录里的文件不移动：%s", it.Rel)
		}
		info, serr := os.Lstat(it.path)
		if serr != nil {
			return nil, fmt.Errorf("文件已经不在了，请重新扫描：%s", it.Rel)
		}
		if isLinkOrIrregular(info.Mode()) || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("这不是普通文件，不移动：%s", it.Rel)
		}
		if info.Size() != it.Size || !info.ModTime().Equal(it.ModTime) {
			return nil, fmt.Errorf("文件在扫描后被改动过，请重新扫描：%s", it.Rel)
		}
	}

	trashDir := filepath.Join(root, TrashDirName)
	batch := now.Format("2006-01-02 150405")
	batchDir := uniquePath(filepath.Join(trashDir, batch))
	if err := os.MkdirAll(batchDir, 0o755); err != nil {
		return nil, fmt.Errorf("「%s」文件夹建不出来：%s", TrashDirName, friendlyErr(err))
	}

	manifest := &MoveManifest{
		Version:   1,
		Batch:     filepath.Base(batchDir),
		Root:      root,
		TrashDir:  trashDir,
		CreatedAt: now,
	}
	for _, it := range items {
		dest := uniquePath(filepath.Join(batchDir, it.Rel))
		manifest.Entries = append(manifest.Entries, ManifestEntry{
			Original: it.path,
			Moved:    dest,
			Rel:      it.Rel,
			Size:     it.Size,
			Status:   "planned",
		})
	}
	manifestPath := uniquePath(filepath.Join(trashDir, "恢复清单-"+filepath.Base(batchDir)+".json"))
	if err := writeManifest(manifestPath, manifest); err != nil {
		return nil, fmt.Errorf("恢复清单写不进去，已取消移动：%s", friendlyErr(err))
	}

	report := &MoveReport{ManifestPath: manifestPath, TrashDir: trashDir, BatchDir: batchDir, Failed: []ManifestEntry{}}
	for i := range manifest.Entries {
		e := &manifest.Entries[i]
		if err := os.MkdirAll(filepath.Dir(e.Moved), 0o755); err != nil {
			e.Status = "failed"
			e.Error = "目标文件夹建不出来：" + friendlyErr(err)
			report.Failed = append(report.Failed, *e)
			_ = writeManifest(manifestPath, manifest)
			continue
		}
		// 真正移动前再确认目标不存在，绝不覆盖。
		e.Moved = uniquePath(e.Moved)
		if err := renameFile(e.Original, e.Moved); err != nil {
			e.Status = "failed"
			e.Error = "移不动（可能正被别的软件打开，或没有权限），文件还在原地：" + friendlyErr(err)
			report.Failed = append(report.Failed, *e)
			_ = writeManifest(manifestPath, manifest)
			continue
		}
		e.Status = "moved"
		report.MovedCount++
		report.MovedBytes += e.Size
		_ = writeManifest(manifestPath, manifest)
	}

	if report.MovedCount > 0 && pointerPath != "" {
		_ = writePointer(pointerPath, manifestPath)
	}
	return report, nil
}

// RestoreLast 按上次移动的恢复清单，把文件移回原位。
// 原位已有同名文件时不覆盖，那个文件留在待删里并报错。
func RestoreLast(pointerPath string) (*RestoreReport, error) {
	manifestPath, err := readPointer(pointerPath)
	if err != nil {
		return nil, fmt.Errorf("没有找到上次移动的记录")
	}
	manifest, err := readManifest(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("恢复清单读不了（可能「%s」已被删掉）：%s", TrashDirName, friendlyErr(err))
	}
	report := &RestoreReport{Failed: []ManifestEntry{}}
	for i := range manifest.Entries {
		e := &manifest.Entries[i]
		if e.Status != "moved" {
			continue
		}
		if _, err := os.Lstat(e.Moved); err != nil {
			e.Error = "待删里的这个文件已经不在了，没法恢复"
			report.Failed = append(report.Failed, *e)
			continue
		}
		if _, err := os.Lstat(e.Original); err == nil {
			e.Error = "原位置已经有同名文件，为不覆盖，先留在待删里"
			report.Failed = append(report.Failed, *e)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(e.Original), 0o755); err != nil {
			e.Error = "原文件夹建不出来：" + friendlyErr(err)
			report.Failed = append(report.Failed, *e)
			continue
		}
		if err := renameFile(e.Moved, e.Original); err != nil {
			e.Error = "移不回去（可能正被别的软件打开），文件还在待删里：" + friendlyErr(err)
			report.Failed = append(report.Failed, *e)
			continue
		}
		e.Status = "restored"
		e.Error = ""
		report.RestoredCount++
		report.RestoredBytes += e.Size
		_ = writeManifest(manifestPath, manifest)
	}
	for _, e := range manifest.Entries {
		if e.Status == "moved" {
			report.Remaining++
		}
	}
	return report, nil
}

// LastMoveSummary 读上次移动清单，给面板显示还剩多少可恢复。
type LastMoveSummary struct {
	HasRecord  bool   `json:"hasRecord"`
	Root       string `json:"root"`
	TrashDir   string `json:"trashDir"`
	Batch      string `json:"batch"`
	MovedCount int    `json:"movedCount"` // 还在待删里、可恢复的数量
	MovedBytes int64  `json:"movedBytes"`
}

func SummarizeLastMove(pointerPath string) LastMoveSummary {
	var s LastMoveSummary
	manifestPath, err := readPointer(pointerPath)
	if err != nil {
		return s
	}
	manifest, err := readManifest(manifestPath)
	if err != nil {
		return s
	}
	s.HasRecord = true
	s.Root = manifest.Root
	s.TrashDir = manifest.TrashDir
	s.Batch = manifest.Batch
	for _, e := range manifest.Entries {
		if e.Status == "moved" {
			s.MovedCount++
			s.MovedBytes += e.Size
		}
	}
	return s
}

// uniquePath 目标已存在时在文件名后加「 (2)」「 (3)」……绝不覆盖。
func uniquePath(p string) string {
	if _, err := os.Lstat(p); os.IsNotExist(err) {
		return p
	}
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for n := 2; ; n++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate
		}
	}
}

func writeManifest(path string, m *MoveManifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readManifest(path string) (*MoveManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m MoveManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

type pointerFile struct {
	ManifestPath string `json:"manifestPath"`
}

func writePointer(pointerPath, manifestPath string) error {
	if err := os.MkdirAll(filepath.Dir(pointerPath), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(pointerFile{ManifestPath: manifestPath})
	if err != nil {
		return err
	}
	return os.WriteFile(pointerPath, data, 0o644)
}

func readPointer(pointerPath string) (string, error) {
	data, err := os.ReadFile(pointerPath)
	if err != nil {
		return "", err
	}
	var p pointerFile
	if err := json.Unmarshal(data, &p); err != nil || p.ManifestPath == "" {
		return "", fmt.Errorf("记录损坏")
	}
	return p.ManifestPath, nil
}
