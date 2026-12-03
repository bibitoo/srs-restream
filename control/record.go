package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// RecordMeta 描述一个录像文件。
type RecordMeta struct {
	ID        string  `json:"id"`
	Stream    string  `json:"stream"`
	File      string  `json:"file"`
	Size      int64   `json:"size"`
	StartedAt string  `json:"started_at"`
	EndedAt   string  `json:"ended_at,omitempty"`
	Duration  float64 `json:"duration"`
	Active    bool    `json:"active"`
	// NeedsRepair 为 true 表示这是未收尾的分片 MP4（容器被强杀、录制进程异常退出等），
	// 浏览器只能播到已写入的位置，需要"修复"（重新封装）后才能正常拖动。
	NeedsRepair bool   `json:"needs_repair,omitempty"`
	URL         string `json:"url"`

	// —— 手机兼容版（转码产物）——
	// 手机浏览器（微信 X5 / Android WebView）普遍不支持 H.264 Level 5.0 与超高分屏，
	// 1080x2176 / 9Mbps / 41fps 这类原片在手机上会直接播不了，需转成 720p/30fps/Level 4.0。
	MobileFile string `json:"mobile_file,omitempty"` // 已转码的文件名，空表示还没转
	MobileURL  string `json:"mobile_url,omitempty"`  // 已转码文件的播放地址
	HasMobile  bool   `json:"has_mobile,omitempty"`  // 是否已有可用的转码产物
	// NeedsTranscode 标记这段录像的原始参数超出手机浏览器能力，手机访问时提示转码。
	NeedsTranscode bool `json:"needs_transcode,omitempty"`
}

// transcodeJob 是一次「转成手机兼容版」的后台任务。
type transcodeJob struct {
	ID        string `json:"id"`
	Status    string `json:"status"`   // running / done / failed
	Progress  int    `json:"progress"` // 0-100
	URL       string `json:"url,omitempty"`
	Error     string `json:"error,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
}

type recItem struct {
	mu         sync.Mutex
	meta       RecordMeta
	cmd        *exec.Cmd
	stopByUser bool
	rotating   bool
	done       chan struct{}
}

// Recorder 负责把 SRS 上的流录制成本地 MP4 文件。
type Recorder struct {
	mu       sync.Mutex
	dir      string
	bin      string
	probe    string
	rtmpBase string
	items    map[string]*recItem // id -> item
	segMin   int

	tjMu     sync.Mutex
	tjobs    map[string]*transcodeJob // id -> 转码任务
	tjActive int                      // 当前在跑的转码数（限制并发，避免打爆 CPU）
}

// maxConcurrentTranscode 同时最多跑几个转码。转码是 CPU 密集活，
// 多开会让直播/混流卡顿，默认串行。
const maxConcurrentTranscode = 1

func NewRecorder(dir, bin, probe, rtmpBase string) *Recorder {
	_ = ensureDir(dir)
	return &Recorder{
		dir: dir, bin: bin, probe: probe, rtmpBase: rtmpBase,
		items: map[string]*recItem{},
		tjobs: map[string]*transcodeJob{},
	}
}

func (r *Recorder) SetSegmentMinutes(m int) {
	r.mu.Lock()
	r.segMin = m
	r.mu.Unlock()
}

func safeName(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	var b strings.Builder
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteRune(c)
		} else {
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "stream"
	}
	return b.String()
}

func (r *Recorder) streamURL(key string) string {
	base := r.rtmpBase
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base + strings.TrimPrefix(key, "/")
}

// Start 开始录制某一路流。
func (r *Recorder) Start(stream string) (RecordMeta, error) {
	stream = strings.TrimPrefix(strings.TrimSpace(stream), "/")
	if stream == "" {
		return RecordMeta{}, fmt.Errorf("流名不能为空")
	}
	r.mu.Lock()
	if rec := r.activeByStreamLocked(stream); rec != nil {
		m := rec.meta
		r.mu.Unlock()
		return m, nil
	}
	now := time.Now()
	base := fmt.Sprintf("%s_%s", safeName(stream), now.Format("20060102-150405"))
	file := base + ".mp4"
	id := base
	item := &recItem{
		done: make(chan struct{}),
		meta: RecordMeta{
			ID:        id,
			Stream:    stream,
			File:      file,
			StartedAt: now.Format(time.RFC3339),
			Active:    true,
		},
	}
	r.items[id] = item
	seg := r.segMin
	r.mu.Unlock()

	path := filepath.Join(r.dir, file)
	args := []string{
		"-y", "-hide_banner", "-loglevel", "warning", "-nostdin",
		"-rw_timeout", "5000000",
		"-i", r.streamURL(stream),
		// 源如果是手机/相机推流，时间基常是 1/16000 之类，统一成 90kHz 更利于播放器解析
		"-c", "copy", "-fflags", "+genpts", "-avoid_negative_ts", "make_zero",
		"-video_track_timescale", "90000",
		"-f", "mp4", "-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-max_muxing_queue_size", "2048",
		path,
	}
	cmd := exec.Command(r.bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		r.mu.Lock()
		delete(r.items, id)
		r.mu.Unlock()
		return item.meta, fmt.Errorf("启动录制失败: %w", err)
	}
	item.mu.Lock()
	item.cmd = cmd
	item.mu.Unlock()
	r.writeMeta(item.meta)

	go r.monitor(item, seg)
	return item.meta, nil
}

// monitor 等待 ffmpeg 结束并收尾（转封装为可快速起播的 MP4）。
func (r *Recorder) monitor(item *recItem, segMin int) {
	var timer <-chan time.Time
	if segMin > 0 {
		t := time.NewTimer(time.Duration(segMin) * time.Minute)
		defer t.Stop()
		timer = t.C
	}
	waitCh := make(chan struct{})
	go func() {
		_ = item.cmd.Wait()
		close(waitCh)
	}()
	for {
		select {
		case <-waitCh:
			goto done
		case <-timer:
			item.mu.Lock()
			item.rotating = true
			cmd := item.cmd
			item.mu.Unlock()
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGINT)
			}
			<-waitCh
			goto done
		}
	}
done:
	r.finalize(item)
	close(item.done)
	item.mu.Lock()
	rotate := item.rotating && !item.stopByUser
	stream := item.meta.Stream
	item.mu.Unlock()
	if rotate {
		if _, err := r.Start(stream); err != nil {
			fmt.Printf("分段录制重启失败: %v\n", err)
		}
	}
}

func (r *Recorder) finalize(item *recItem) {
	item.mu.Lock()
	meta := item.meta
	item.mu.Unlock()
	path := filepath.Join(r.dir, meta.File)

	item.mu.Lock()
	meta.Active = false
	meta.EndedAt = time.Now().Format(time.RFC3339)
	item.mu.Unlock()

	// 录制过程中写入的是「分片 MP4」（边写边可用，但没有完整索引、时长未知），
	// 停止后转封装成带完整索引的标准 MP4，浏览器才能正常显示时长、拖动进度条。
	_ = r.remuxFaststart(path)
	meta.Size = fileSize(path)
	meta.Duration = r.probeDuration(path)
	r.writeMeta(meta)

	item.mu.Lock()
	item.meta = meta
	item.mu.Unlock()

	r.mu.Lock()
	delete(r.items, meta.ID)
	r.mu.Unlock()
}

// remuxFaststart 把分片 MP4 转封装成带完整索引的标准 MP4（原地替换）。
// 只做 -c copy，不重新编码，速度取决于磁盘 IO。
func (r *Recorder) remuxFaststart(path string) error {
	if st, err := os.Stat(path); err != nil || st.Size() == 0 {
		return fmt.Errorf("文件为空或不存在")
	}
	tmp := path + ".remux.mp4"
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-i", path,
		"-c", "copy", "-fflags", "+genpts", "-avoid_negative_ts", "make_zero",
		"-video_track_timescale", "90000",
		"-movflags", "+faststart", tmp}
	if out, err := exec.Command(r.bin, args...).CombinedOutput(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("转封装失败: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if fi, err := os.Stat(tmp); err != nil || fi.Size() == 0 {
		_ = os.Remove(tmp)
		return fmt.Errorf("转封装产出为空")
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// RecordBrief 是"某路流正在录制"的简要状态。
type RecordBrief struct {
	ID        string  `json:"id"`
	StartedAt string  `json:"started_at"`
	Duration  float64 `json:"duration"`
	Size      int64   `json:"size"`
}

// ActiveByStream 返回 流名 → 正在录制的简报。
func (r *Recorder) ActiveByStream() map[string]RecordBrief {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]RecordBrief, len(r.items))
	for _, it := range r.items {
		m := it.meta
		var dur float64
		if t, err := time.Parse(time.RFC3339, m.StartedAt); err == nil {
			dur = time.Since(t).Seconds()
		}
		out[m.Stream] = RecordBrief{ID: m.ID, StartedAt: m.StartedAt, Duration: dur, Size: fileSize(filepath.Join(r.dir, m.File))}
	}
	return out
}

// HLS 为录像生成 HLS 切片（-c copy，不转码），用于手机/微信内置浏览器等
// 对整段大 MP4 支持不好的场景。生成结果放在 /data/hls/<id>/index.m3u8。
func (r *Recorder) HLS(id string) (string, string, error) {
	m, ok := r.Get(id)
	if !ok {
		return "", "", errNotFound
	}
	if m.Active {
		return "", "", fmt.Errorf("正在录制中，停止后才能生成 HLS")
	}
	src := filepath.Join(r.dir, m.File)
	if !fileExists(src) {
		return "", "", errNotFound
	}
	base := filepath.Join(filepath.Dir(r.dir), "hls")
	dir := filepath.Join(base, m.ID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", "", err
	}
	idx := filepath.Join(dir, "index.m3u8")
	// 已生成且比源文件新，直接复用
	if st, err := os.Stat(idx); err == nil {
		if si, err2 := os.Stat(src); err2 == nil && st.ModTime().After(si.ModTime()) {
			return m.ID, "/hls/" + m.ID + "/index.m3u8", nil
		}
	}
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-i", src,
		"-c", "copy", "-f", "hls", "-hls_time", "6", "-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(dir, "seg_%05d.ts"), idx}
	if out, err := exec.Command(r.bin, args...).CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("生成 HLS 失败: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if !fileExists(idx) {
		return "", "", fmt.Errorf("生成 HLS 失败：没有产出播放列表")
	}
	return m.ID, "/hls/" + m.ID + "/index.m3u8", nil
}

// ---------- 手机兼容版（内置转码） ----------

// mobileFileName 手机兼容版的命名：<id>_mobile.mp4（与原片同目录）。
func mobileFileName(id string) string { return id + "_mobile.mp4" }

// SourcePath 返回录像原片的绝对路径（不存在时返回空串）。
func (r *Recorder) SourcePath(id string) string {
	m, ok := r.Get(id)
	if !ok {
		return ""
	}
	p := filepath.Join(r.dir, m.File)
	if !fileExists(p) {
		return ""
	}
	return p
}

// HasMobile 判断是否已有可用的手机兼容版，有则返回文件名。
// 「可用」= 文件存在且非空（转码中途失败留下的残片不会被误认）。
func (r *Recorder) HasMobile(id string) (string, bool) {
	name := mobileFileName(id)
	p := filepath.Join(r.dir, name)
	if st, err := os.Stat(p); err == nil && st.Size() > 0 {
		return name, true
	}
	return "", false
}

// TranscodeStatus 查询转码状态：磁盘产物优先（重启后也能认），其次内存任务。
func (r *Recorder) TranscodeStatus(id string) transcodeJob {
	if name, has := r.HasMobile(id); has {
		return transcodeJob{ID: id, Status: "done", Progress: 100, URL: "/media/" + name}
	}
	r.tjMu.Lock()
	defer r.tjMu.Unlock()
	if j, ok := r.tjobs[id]; ok {
		return *j
	}
	return transcodeJob{ID: id, Status: "idle"}
}

// VideoInfo 转码前需要知道的源参数，也用于给用户解释"为什么要转"。
type VideoInfo struct {
	Width   int     `json:"width"`
	Height  int     `json:"height"`
	Level   int     `json:"level"`   // H.264 level * 10（50 表示 Level 5.0）
	FPS     float64 `json:"fps"`
	Bitrate int64   `json:"bitrate"` // 视频码率 bps
	Codec   string  `json:"codec,omitempty"`
}

// probeVideo 读第一路视频流的参数。
func (r *Recorder) probeVideo(path string) VideoInfo {
	var vi VideoInfo
	out, err := exec.Command(r.probe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height,level,avg_frame_rate,bit_rate",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		return vi
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return vi
	}
	f := strings.Split(line, ",")
	get := func(i int) string {
		if i < len(f) {
			return strings.TrimSpace(f[i])
		}
		return ""
	}
	vi.Codec = get(0)
	vi.Width, _ = strconv.Atoi(get(1))
	vi.Height, _ = strconv.Atoi(get(2))
	vi.Level, _ = strconv.Atoi(get(3))
	if rp := get(4); strings.Contains(rp, "/") {
		parts := strings.SplitN(rp, "/", 2)
		num, _ := strconv.ParseFloat(parts[0], 64)
		den, _ := strconv.ParseFloat(parts[1], 64)
		if den > 0 {
			vi.FPS = num / den
		}
	} else if rp != "" && rp != "N/A" {
		vi.FPS, _ = strconv.ParseFloat(rp, 64)
	}
	if b := get(5); b != "" && b != "N/A" {
		vi.Bitrate, _ = strconv.ParseInt(b, 10, 64)
	}
	return vi
}

// NeedsMobileTranscode 判断这段录像是否值得转成手机兼容版：
// 超 Level 4.1 的宏块规模、Level 5.x、非标准高帧率、或文件本身过大。
func NeedsMobileTranscode(vi VideoInfo, size int64) bool {
	if vi.Width > 0 && vi.Height > 0 {
		mbs := ((vi.Width + 15) / 16) * ((vi.Height + 15) / 16)
		if mbs > 8192 { // Level 4.1 的 MaxFS
			return true
		}
	}
	if vi.Level >= 50 {
		return true
	}
	if vi.FPS > 32 {
		return true
	}
	if size > 200<<20 { // 200MB 以上，手机整段加载很吃力
		return true
	}
	return false
}

// Transcode 启动「转成手机兼容版」（异步）。已转过则直接返回 done。
func (r *Recorder) Transcode(id string) (transcodeJob, error) {
	if name, has := r.HasMobile(id); has {
		return transcodeJob{ID: id, Status: "done", Progress: 100, URL: "/media/" + name}, nil
	}
	m, ok := r.Get(id)
	if !ok {
		return transcodeJob{}, errNotFound
	}
	if m.Active {
		return transcodeJob{}, fmt.Errorf("正在录制中，停止后才能转码")
	}
	src := filepath.Join(r.dir, m.File)
	if !fileExists(src) {
		return transcodeJob{}, errNotFound
	}

	r.tjMu.Lock()
	if j, exists := r.tjobs[id]; exists && j.Status == "running" {
		cp := *j
		r.tjMu.Unlock()
		return cp, nil
	}
	if r.tjActive >= maxConcurrentTranscode {
		r.tjMu.Unlock()
		return transcodeJob{}, fmt.Errorf("已有转码任务在进行中，请稍后再试（转码较耗 CPU，串行执行）")
	}
	// 磁盘预检：产物约源文件 30%~60%，留一半余量即可
	if free, err := freeDisk(r.dir); err == nil && free > 0 && free < m.Size/2 {
		r.tjMu.Unlock()
		return transcodeJob{}, fmt.Errorf("磁盘空间不足：剩余 %s，至少需要 %s", humanBytes(free), humanBytes(m.Size/2))
	}
	job := &transcodeJob{ID: id, Status: "running", Progress: 0, StartedAt: nowStr()}
	r.tjobs[id] = job
	r.tjActive++
	cp := *job
	r.tjMu.Unlock()

	go r.runTranscode(id, src, filepath.Join(r.dir, mobileFileName(id)), m.Duration)
	return cp, nil
}

func (r *Recorder) setJobProgress(id string, pct int) {
	r.tjMu.Lock()
	if j, ok := r.tjobs[id]; ok && j.Status == "running" {
		if pct > j.Progress {
			j.Progress = pct
		}
	}
	r.tjMu.Unlock()
}

func (r *Recorder) finishJob(id, status, url, errMsg string) {
	r.tjMu.Lock()
	if j, ok := r.tjobs[id]; ok {
		j.Status = status
		j.URL = url
		j.Error = errMsg
		if status == "done" {
			j.Progress = 100
		}
	}
	if r.tjActive > 0 {
		r.tjActive--
	}
	r.tjMu.Unlock()
}

// runTranscode 真正跑 ffmpeg：缩到 720p、30fps、Level 4.0、约 3.5Mbps，并做 faststart。
// 先写 .part 临时文件，成功后再改名，避免半成品被当成可用产物。
func (r *Recorder) runTranscode(id, src, dst string, dur float64) {
	vi := r.probeVideo(src)
	if dur <= 0 {
		dur = r.probeDuration(src)
	}
	if dur <= 0 {
		dur = 1
	}

	// 竖屏按宽限 720、横屏按高限 720；小分辨率不放大
	scale := "scale=trunc(iw/2)*2:trunc(ih/2)*2"
	if vi.Width > 0 && vi.Height > 0 {
		if vi.Height > vi.Width {
			if vi.Width > 720 {
				scale = "scale=720:-2"
			}
		} else if vi.Height > 720 {
			scale = "scale=-2:720"
		}
	}

	tmp := dst + ".part"
	_ = os.Remove(tmp)

	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-i", src,
		"-vf", scale, "-r", "30",
		"-c:v", "libx264", "-profile:v", "main", "-level", "4.0",
		"-preset", "veryfast", "-crf", "24",
		"-maxrate", "3500k", "-bufsize", "7000k",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		"-movflags", "+faststart",
		"-progress", "pipe:1", "-nostats",
		"-f", "mp4", tmp,
	}
	cmd := exec.Command(r.bin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		r.finishJob(id, "failed", "", "无法读取 ffmpeg 输出："+err.Error())
		return
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		r.finishJob(id, "failed", "", "启动 ffmpeg 失败："+err.Error())
		return
	}

	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "out_time_us=") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "out_time_us="))
		us, e := strconv.ParseInt(raw, 10, 64)
		if e != nil || us <= 0 {
			continue
		}
		// 进度跟真实时间轴对齐：硬件/多核下 ffmpeg 跑得比实时快，这里按已处理时长算
		pct := int(float64(us) / 1e6 / dur * 100)
		if pct > 99 {
			pct = 99
		}
		r.setJobProgress(id, pct)
	}
	if err := cmd.Wait(); err != nil {
		_ = os.Remove(tmp)
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		r.finishJob(id, "failed", "", "转码失败："+msg)
		return
	}
	if st, err := os.Stat(tmp); err != nil || st.Size() == 0 {
		_ = os.Remove(tmp)
		r.finishJob(id, "failed", "", "转码失败：没有产出有效文件")
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		r.finishJob(id, "failed", "", "转码产物落盘失败："+err.Error())
		return
	}
	r.finishJob(id, "done", "/media/"+filepath.Base(dst), "")
}

// freeDisk 返回 path 所在文件系统的可用字节数。
func freeDisk(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// humanBytes 人类可读的字节数。
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	f := float64(n)
	i := -1
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// Repair 对已存在的录像重新转封装（修复索引/时长），用于早期录制或异常中断的文件。
func (r *Recorder) Repair(id string) (RecordMeta, error) {
	r.mu.Lock()
	for _, it := range r.items {
		if it.meta.ID == id || it.meta.File == id {
			r.mu.Unlock()
			return RecordMeta{}, fmt.Errorf("该录像正在录制中，请先停止再修复")
		}
	}
	r.mu.Unlock()

	m, ok := r.Get(id)
	if !ok {
		return RecordMeta{}, errNotFound
	}
	path := filepath.Join(r.dir, m.File)
	if err := r.remuxFaststart(path); err != nil {
		return m, err
	}
	m.Size = fileSize(path)
	m.Duration = r.probeDuration(path)
	if m.StartedAt == "" {
		if _, t := parseName(m.File); !t.IsZero() {
			m.StartedAt = t.Format(time.RFC3339)
		}
	}
	r.writeMeta(m)
	return m, nil
}

// isFragmentedMP4 通过顶层 box 判断文件是不是「分片 MP4」。
// 普通 MP4 是 ftyp/moov/mdat；分片 MP4 在 mdat 之前会有 moof。
func isFragmentedMP4(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	hdr := make([]byte, 8)
	off := int64(0)
	for i := 0; i < 64; i++ {
		if _, err := f.ReadAt(hdr, off); err != nil {
			return false
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		switch typ {
		case "moof":
			return true
		case "mdat":
			return false // 走到数据区前都没有 moof，说明是普通 MP4
		}
		if size < 8 {
			return false
		}
		off += size
	}
	return false
}

// RecoverOrphans 修复"没收尾"的录像：容器被强杀、录制进程异常退出时，
// 文件只剩分片 MP4，meta 里还停在 active=true。启动时扫一遍并自动重新封装。
func (r *Recorder) RecoverOrphans() {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return
	}
	// 正在录制的文件不动
	r.mu.Lock()
	inUse := map[string]bool{}
	for _, it := range r.items {
		inUse[it.meta.File] = true
	}
	r.mu.Unlock()

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(name), ".mp4") {
			continue
		}
		if inUse[name] {
			continue
		}
		// 手机兼容版是派生文件，不参与「未收尾」判定与自动重封装
		if strings.HasSuffix(strings.ToLower(name), "_mobile.mp4") {
			continue
		}
		path := filepath.Join(r.dir, name)
		size := fileSize(path)
		if size <= 0 {
			continue
		}

		var meta RecordMeta
		metaPath := filepath.Join(r.dir, strings.TrimSuffix(name, ".mp4")+".json")
		hasMeta := false
		if b, err := os.ReadFile(metaPath); err == nil {
			if json.Unmarshal(b, &meta) == nil && meta.File != "" {
				hasMeta = true
			}
		}

		orphan := hasMeta && meta.Active
		fragmented := isFragmentedMP4(path)
		if !orphan && !fragmented {
			continue
		}
		// 超大文件启动时不自动转封装，避免占满磁盘；留给界面手动「修复」
		if size > 2<<30 {
			fmt.Printf("录像 %s 未收尾（%d MB），体积较大，跳过自动修复\n", name, size>>20)
			continue
		}

		fmt.Printf("发现未收尾的录像 %s，正在重新封装…\n", name)
		if err := r.remuxFaststart(path); err != nil {
			fmt.Printf("录像 %s 修复失败: %v\n", name, err)
			continue
		}
		if !hasMeta {
			stream, t := parseName(name)
			meta = RecordMeta{ID: strings.TrimSuffix(name, ".mp4"), Stream: stream, File: name}
			if !t.IsZero() {
				meta.StartedAt = t.Format(time.RFC3339)
			}
		}
		meta.Active = false
		meta.NeedsRepair = false
		meta.Size = fileSize(path)
		meta.Duration = r.probeDuration(path)
		if meta.EndedAt == "" {
			meta.EndedAt = time.Now().Format(time.RFC3339)
		}
		r.writeMeta(meta)
		fmt.Printf("录像 %s 已修复: %.1f 秒, %d MB\n", name, meta.Duration, meta.Size>>20)
	}
}

func fileSize(p string) int64 {
	if st, err := os.Stat(p); err == nil {
		return st.Size()
	}
	return 0
}

// probeDuration 用 ffprobe 读取时长（秒）。
func (r *Recorder) probeDuration(p string) float64 {
	out, err := exec.Command(r.probe, "-v", "error",
		"-show_entries", "format=duration", "-of", "default=nw=1:nk=1", p).Output()
	if err != nil {
		return 0
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0
	}
	return v
}

func (r *Recorder) writeMeta(m RecordMeta) {
	p := filepath.Join(r.dir, strings.TrimSuffix(m.File, ".mp4")+".json")
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(p, b, 0644)
}

func (r *Recorder) activeByStreamLocked(stream string) *recItem {
	for _, it := range r.items {
		if it.meta.Stream == stream {
			return it
		}
	}
	return nil
}

// Stop 停止某条录像。
func (r *Recorder) Stop(id string) error {
	r.mu.Lock()
	item, ok := r.items[id]
	r.mu.Unlock()
	if !ok {
		return errNotFound
	}
	item.mu.Lock()
	item.stopByUser = true
	cmd := item.cmd
	item.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	select {
	case <-item.done:
	case <-time.After(20 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return nil
}

// StopAsync 后台停止录制，立刻返回，避免阻塞 SRS 的 http_hooks（否则 hook 会超时）。
func (r *Recorder) StopAsync(id string) {
	go func() {
		if err := r.Stop(id); err != nil {
			fmt.Printf("停止录制 %s 失败: %v\n", id, err)
		}
	}()
}

// StopByStream 按流名异步停止录制（供 on_unpublish 回调使用）。
func (r *Recorder) StopByStream(stream string) {
	r.mu.Lock()
	var ids []string
	for _, it := range r.items {
		if it.meta.Stream == stream {
			ids = append(ids, it.meta.ID)
		}
	}
	r.mu.Unlock()
	for _, id := range ids {
		r.StopAsync(id)
	}
}

// Reconcile 兜底巡检：某个流已经从 SRS 下线（hook 丢失、SRS 重启等），
// 但录制还挂着时，主动收尾，避免文件长期停在"未收尾"状态。
func (r *Recorder) Reconcile(online map[string]bool) []string {
	r.mu.Lock()
	var stale []string
	for _, it := range r.items {
		if !online[it.meta.Stream] {
			stale = append(stale, it.meta.ID)
		}
	}
	r.mu.Unlock()
	for _, id := range stale {
		fmt.Printf("巡检：流已下线但仍在录制，停止 %s\n", id)
		r.StopAsync(id)
	}
	return stale
}

// Active 返回正在录制的列表。
func (r *Recorder) Active() []RecordMeta {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RecordMeta, 0, len(r.items))
	for _, it := range r.items {
		out = append(out, it.meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	return out
}

// List 返回录像列表（磁盘为准，合并侧车元数据）。
func (r *Recorder) List() []RecordMeta {
	r.mu.Lock()
	active := map[string]bool{}
	for _, it := range r.items {
		active[it.meta.File] = true
	}
	r.mu.Unlock()

	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return nil
	}
	out := []RecordMeta{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mp4") {
			continue
		}
		// 手机兼容版是「原片的派生文件」，通过原片卡片的 has_mobile/mobile_url 体现，
		// 不能再单独列成一条录像，否则列表里会出现重复项。
		if strings.HasSuffix(strings.ToLower(e.Name()), "_mobile.mp4") {
			continue
		}
		path := filepath.Join(r.dir, e.Name())
		metaPath := filepath.Join(r.dir, strings.TrimSuffix(e.Name(), ".mp4")+".json")
		var m RecordMeta
		if b, err := os.ReadFile(metaPath); err == nil {
			if json.Unmarshal(b, &m) == nil && m.File != "" {
				m.Size = fileSize(path)
				m.Active = active[e.Name()]
				m.NeedsRepair = !m.Active && isFragmentedMP4(path)
				if m.Active {
					// 录制中：时长按开始时间推算，前端用来显示"已录 N 分钟"
					if t, err := time.Parse(time.RFC3339, m.StartedAt); err == nil {
						m.Duration = time.Since(t).Seconds()
					}
				}
				out = append(out, m)
				continue
			}
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		stream, _ := parseName(e.Name())
		m = RecordMeta{
			ID:        strings.TrimSuffix(e.Name(), ".mp4"),
			Stream:    stream,
			File:      e.Name(),
			Size:      st.Size(),
			StartedAt: st.ModTime().Format(time.RFC3339),
			Active:    active[e.Name()],
		}
		out = append(out, m)
	}
	// 补「手机兼容版」信息：只查文件是否已存在，不做 probe，避免列表刷新变慢。
	for i := range out {
		if name, has := r.HasMobile(out[i].ID); has {
			out[i].MobileFile = name
			out[i].HasMobile = true
			out[i].MobileURL = "/media/" + name
		}
		// 大文件在手机内置浏览器里基本播不动，先给个提示位；真正的参数判断在转码接口里做。
		out[i].NeedsTranscode = out[i].Size > 200<<20
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	return out
}

// parseName 从文件名反解流名与开始时间（xxx_20240101-120000.mp4）。
func parseName(file string) (stream string, t time.Time) {
	base := strings.TrimSuffix(file, ".mp4")
	i := strings.LastIndex(base, "_")
	if i < 0 {
		return base, time.Time{}
	}
	stream = base[:i]
	if ts, err := time.Parse("20060102-150405", base[i+1:]); err == nil {
		t = ts
	}
	return stream, t
}

// Get 返回单个录像元数据。
func (r *Recorder) Get(id string) (RecordMeta, bool) {
	for _, m := range r.List() {
		if m.ID == id || m.File == id {
			return m, true
		}
	}
	return RecordMeta{}, false
}

// Delete 删除录像文件。
func (r *Recorder) Delete(id string) error {
	r.mu.Lock()
	for _, it := range r.items {
		if it.meta.ID == id || it.meta.File == id {
			r.mu.Unlock()
			return fmt.Errorf("该录像正在录制中，请先停止")
		}
	}
	r.mu.Unlock()

	m, ok := r.Get(id)
	if !ok {
		return errNotFound
	}
	path := filepath.Join(r.dir, m.File)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(filepath.Join(r.dir, strings.TrimSuffix(m.File, ".mp4")+".json"))
	_ = os.RemoveAll(filepath.Join(filepath.Dir(r.dir), "hls", m.ID))
	// 手机兼容版与转码残片一并清掉，避免删了原片还留个几十上百 MB 的孤儿文件
	_ = os.Remove(filepath.Join(r.dir, mobileFileName(m.ID)))
	_ = os.Remove(filepath.Join(r.dir, mobileFileName(m.ID)+".part"))
	return nil
}

// StopAll 停止所有录制（退出时调用）。
func (r *Recorder) StopAll() {
	for _, m := range r.Active() {
		_ = r.Stop(m.ID)
	}
}
