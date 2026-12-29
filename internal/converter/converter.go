package converter

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andreassag/morphic/internal/shared"
	"github.com/disintegration/imaging"
)

// HWAccelProfile defines a detected hardware acceleration encoder profile.
type HWAccelProfile struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"` // "nvenc", "qsv", "amf", "vaapi", "videotoolbox"
	Encoders []string `json:"encoders"`
}

var (
	hwaccelsOnce     sync.Once
	cachedHWAccels   []HWAccelProfile
	encoderCacheMu   sync.RWMutex
	encoderAvailable = make(map[string]bool)
)

// probeVideoBitrate returns the total bitrate (bits/s) of source, or 0 on failure.
func probeVideoBitrate(ctx context.Context, source, ffmpegBin string) int64 {
	probeBin := strings.Replace(ffmpegBin, "ffmpeg", "ffprobe", 1)
	if _, err := exec.LookPath(probeBin); err != nil {
		return 0
	}
	src := shared.PathForBin(probeBin, source)
	out, err := exec.CommandContext(ctx, probeBin,
		"-v", "quiet",
		"-show_entries", "format=bit_rate",
		"-of", "default=noprint_wrappers=1",
		src).Output()
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "bit_rate=") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "bit_rate="))
			if n, err := strconv.ParseInt(val, 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// ffmpegHasEncoder checks if the given binary lists a particular encoder in -encoders.
func ffmpegHasEncoder(ctx context.Context, bin, encoder string) bool {
	key := bin + ":" + encoder
	encoderCacheMu.RLock()
	val, ok := encoderAvailable[key]
	encoderCacheMu.RUnlock()
	if ok {
		return val
	}

	out, err := exec.CommandContext(ctx, bin, "-hide_banner", "-encoders").Output()
	has := false
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, encoder) {
				has = true
				break
			}
		}
	}
	encoderCacheMu.Lock()
	encoderAvailable[key] = has
	encoderCacheMu.Unlock()
	return has
}

// ffmpegCanEncode performs a fast single-frame probe to ensure the encoder can actually initialize in this environment.
func ffmpegCanEncode(ctx context.Context, bin, encoder string) bool {
	if !ffmpegHasEncoder(ctx, bin, encoder) {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, bin,
		"-hide_banner",
		"-loglevel", "error",
		"-f", "lavfi",
		"-i", "color=black:s=64x64:d=0.04",
		"-c:v", encoder,
		"-frames:v", "1",
		"-f", "null",
		"-",
	)
	return cmd.Run() == nil
}

// DetectAvailableHWAccels probes available GPU hardware encoders (cached via sync.Once).
func DetectAvailableHWAccels(ctx context.Context) []HWAccelProfile {
	hwaccelsOnce.Do(func() {
		bin := "ffmpeg"
		if candidates := shared.FFmpegCandidates(); len(candidates) > 0 {
			bin = candidates[0]
		} else {
			return
		}

		var profiles []HWAccelProfile

		// NVENC (NVIDIA)
		var nvencEncoders []string
		for _, enc := range []string{"h264_nvenc", "hevc_nvenc", "av1_nvenc"} {
			if ffmpegCanEncode(ctx, bin, enc) {
				nvencEncoders = append(nvencEncoders, enc)
			}
		}
		if len(nvencEncoders) > 0 {
			profiles = append(profiles, HWAccelProfile{
				Name:     "NVIDIA NVENC",
				Type:     "nvenc",
				Encoders: nvencEncoders,
			})
		}

		// QSV (Intel QuickSync)
		var qsvEncoders []string
		for _, enc := range []string{"h264_qsv", "hevc_qsv", "av1_qsv"} {
			if ffmpegCanEncode(ctx, bin, enc) {
				qsvEncoders = append(qsvEncoders, enc)
			}
		}
		if len(qsvEncoders) > 0 {
			profiles = append(profiles, HWAccelProfile{
				Name:     "Intel QuickSync (QSV)",
				Type:     "qsv",
				Encoders: qsvEncoders,
			})
		}

		// AMF (AMD)
		var amfEncoders []string
		for _, enc := range []string{"h264_amf", "hevc_amf", "av1_amf"} {
			if ffmpegCanEncode(ctx, bin, enc) {
				amfEncoders = append(amfEncoders, enc)
			}
		}
		if len(amfEncoders) > 0 {
			profiles = append(profiles, HWAccelProfile{
				Name:     "AMD AMF",
				Type:     "amf",
				Encoders: amfEncoders,
			})
		}

		// VAAPI (Linux)
		var vaapiEncoders []string
		for _, enc := range []string{"h264_vaapi", "hevc_vaapi", "av1_vaapi"} {
			if ffmpegCanEncode(ctx, bin, enc) {
				vaapiEncoders = append(vaapiEncoders, enc)
			}
		}
		if len(vaapiEncoders) > 0 {
			profiles = append(profiles, HWAccelProfile{
				Name:     "VAAPI",
				Type:     "vaapi",
				Encoders: vaapiEncoders,
			})
		}

		// VideoToolbox (Apple)
		var vtEncoders []string
		for _, enc := range []string{"h264_videotoolbox", "hevc_videotoolbox"} {
			if ffmpegCanEncode(ctx, bin, enc) {
				vtEncoders = append(vtEncoders, enc)
			}
		}
		if len(vtEncoders) > 0 {
			profiles = append(profiles, HWAccelProfile{
				Name:     "Apple VideoToolbox",
				Type:     "videotoolbox",
				Encoders: vtEncoders,
			})
		}

		cachedHWAccels = profiles
	})

	return cachedHWAccels
}

// getVideoEncoder returns the ffmpeg encoder name for the given codec ID and requested hardware accelerator.
func getVideoEncoder(ctx context.Context, codec, hwaccel string) (string, error) {
	bin := "ffmpeg"
	if candidates := shared.FFmpegCandidates(); len(candidates) > 0 {
		bin = candidates[0]
	}

	hwaccel = strings.ToLower(strings.TrimSpace(hwaccel))
	if hwaccel == "auto" {
		// Try best available hardware encoder
		for _, hw := range []string{"nvenc", "qsv", "amf", "vaapi", "videotoolbox"} {
			if enc, err := getHWEncoderName(ctx, bin, codec, hw); err == nil && enc != "" {
				return enc, nil
			}
		}
	} else if hwaccel != "" {
		if enc, err := getHWEncoderName(ctx, bin, codec, hwaccel); err == nil && enc != "" {
			return enc, nil
		}
	}

	// Fallback to software encoders
	switch codec {
	case "h264":
		return "libx264", nil
	case "h265":
		return "libx265", nil
	case "av1":
		for _, enc := range []string{"libsvtav1", "libaom-av1"} {
			if ffmpegHasEncoder(ctx, bin, enc) {
				return enc, nil
			}
		}
		return "", fmt.Errorf("no AV1 encoder available (libsvtav1 or libaom-av1 required)")
	case "vp8":
		return "libvpx", nil
	case "vp9":
		return "libvpx-vp9", nil
	}
	return "", fmt.Errorf("unknown codec: %s", codec)
}

func getHWEncoderName(ctx context.Context, bin, codec, hw string) (string, error) {
	switch hw {
	case "nvenc":
		switch codec {
		case "h264":
			if ffmpegCanEncode(ctx, bin, "h264_nvenc") {
				return "h264_nvenc", nil
			}
		case "h265":
			if ffmpegCanEncode(ctx, bin, "hevc_nvenc") {
				return "hevc_nvenc", nil
			}
		case "av1":
			if ffmpegCanEncode(ctx, bin, "av1_nvenc") {
				return "av1_nvenc", nil
			}
		}
	case "qsv":
		switch codec {
		case "h264":
			if ffmpegCanEncode(ctx, bin, "h264_qsv") {
				return "h264_qsv", nil
			}
		case "h265":
			if ffmpegCanEncode(ctx, bin, "hevc_qsv") {
				return "hevc_qsv", nil
			}
		case "av1":
			if ffmpegCanEncode(ctx, bin, "av1_qsv") {
				return "av1_qsv", nil
			}
		}
	case "amf":
		switch codec {
		case "h264":
			if ffmpegCanEncode(ctx, bin, "h264_amf") {
				return "h264_amf", nil
			}
		case "h265":
			if ffmpegCanEncode(ctx, bin, "hevc_amf") {
				return "hevc_amf", nil
			}
		case "av1":
			if ffmpegCanEncode(ctx, bin, "av1_amf") {
				return "av1_amf", nil
			}
		}
	case "vaapi":
		switch codec {
		case "h264":
			if ffmpegCanEncode(ctx, bin, "h264_vaapi") {
				return "h264_vaapi", nil
			}
		case "h265":
			if ffmpegCanEncode(ctx, bin, "hevc_vaapi") {
				return "hevc_vaapi", nil
			}
		case "av1":
			if ffmpegCanEncode(ctx, bin, "av1_vaapi") {
				return "av1_vaapi", nil
			}
		}
	case "videotoolbox":
		switch codec {
		case "h264":
			if ffmpegCanEncode(ctx, bin, "h264_videotoolbox") {
				return "h264_videotoolbox", nil
			}
		case "h265":
			if ffmpegCanEncode(ctx, bin, "hevc_videotoolbox") {
				return "hevc_videotoolbox", nil
			}
		}
	}
	return "", fmt.Errorf("hwaccel %s not available for codec %s", hw, codec)
}

func validateImageTargetExt(targetExt string) (string, error) {
	if targetExt == "" {
		return "", fmt.Errorf("invalid target extension")
	}
	if strings.Contains(targetExt, "\x00") || strings.ContainsAny(targetExt, `/\`) || strings.Contains(targetExt, "..") {
		return "", fmt.Errorf("invalid target extension")
	}
	for _, r := range targetExt {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid target extension")
		}
	}

	ext := shared.NormaliseExt(normaliseTargetExt(targetExt))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".bmp", ".tif", ".tiff", ".webp", ".avif", ".ico":
		return ext, nil
	default:
		return "", fmt.Errorf("unsupported target extension: %s", targetExt)
	}
}

func validateVideoTargetExt(targetExt string) (string, error) {
	if targetExt == "" {
		return "", fmt.Errorf("invalid target extension")
	}
	if strings.Contains(targetExt, "\x00") || strings.ContainsAny(targetExt, `/\`) || strings.Contains(targetExt, "..") {
		return "", fmt.Errorf("invalid target extension")
	}
	for _, r := range targetExt {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid target extension")
		}
	}

	ext := shared.NormaliseExt(normaliseTargetExt(targetExt))
	if _, ok := canonicalVideo[ext]; ok {
		return ext, nil
	}
	return "", fmt.Errorf("unsupported target extension: %s", targetExt)
}

// IsValidTargetExt reports whether ext is a recognised image or video output extension.
func IsValidTargetExt(ext string) bool {
	_, imgErr := validateImageTargetExt(ext)
	if imgErr == nil {
		return true
	}
	_, vidErr := validateVideoTargetExt(ext)
	return vidErr == nil
}

func uniqueDestination(dir, stem, ext string) string {
	dest := filepath.Join(dir, stem+ext)
	if _, err := os.Stat(dest); err != nil {
		return dest
	}
	for i := 1; ; i++ {
		var suffix string
		if i == 1 {
			suffix = "_converted"
		} else {
			suffix = fmt.Sprintf("_converted_%d", i)
		}
		cand := filepath.Join(dir, stem+suffix+ext)
		if _, err := os.Stat(cand); err != nil {
			return cand
		}
	}
}

// ConvertImage converts an image file using the imaging library or ffmpeg.
func ConvertImage(ctx context.Context, source, targetExt, outputDir string) (string, error) {
	if !filepath.IsAbs(source) || strings.Contains(source, "\x00") {
		return "", fmt.Errorf("invalid source path")
	}
	ext, err := validateImageTargetExt(targetExt)
	if err != nil {
		return "", err
	}

	stem := strings.TrimSuffix(filepath.Base(source), filepath.Ext(source))
	targetDir := filepath.Dir(source)
	if outputDir != "" {
		if err := os.MkdirAll(outputDir, 0755); err != nil {
			return "", fmt.Errorf("creating output directory: %w", err)
		}
		targetDir = outputDir
	}

	dest := uniqueDestination(targetDir, stem, ext)

	sourceExt := shared.NormaliseExt(filepath.Ext(source))
	if sourceExt == ".avif" || ext == ".avif" {
		return convertImageByFFmpeg(ctx, source, dest, ext)
	}

	img, err := imaging.Open(source)
	if err != nil {
		// Fallback to ffmpeg conversion for formats imaging cannot decode
		return convertImageByFFmpeg(ctx, source, dest, ext)
	}

	opts := []imaging.EncodeOption{}
	extLower := strings.ToLower(ext)
	if extLower == ".jpg" || extLower == ".jpeg" {
		opts = append(opts, imaging.JPEGQuality(95))
	}

	if err := imaging.Save(img, dest, opts...); err != nil {
		// Fallback to ffmpeg for formats imaging can't encode
		return convertImageByFFmpeg(ctx, source, dest, ext)
	}

	return dest, nil
}

func convertImageByFFmpeg(ctx context.Context, source, dest, ext string) (string, error) {
	candidates := shared.FFmpegCandidates()
	if len(candidates) == 0 {
		return "", fmt.Errorf("ffmpeg is not installed or not on PATH")
	}

	extLower := strings.ToLower(ext)

	var lastErr error
	for _, bin := range candidates {
		src := shared.PathForBin(bin, source)
		dst := shared.PathForBin(bin, dest)
		args := []string{"-y", "-i", src}

		if extLower == ".avif" {
			args = append(args, "-vf", "crop=trunc(iw/2)*2:trunc(ih/2)*2,format=yuv420p")
			if ffmpegHasEncoder(ctx, bin, "libsvtav1") {
				args = append(args, "-c:v", "libsvtav1", "-crf", "28", "-preset", "8")
			} else if ffmpegHasEncoder(ctx, bin, "libaom-av1") {
				args = append(args, "-c:v", "libaom-av1", "-crf", "28", "-cpu-used", "4")
			} else {
				return "", fmt.Errorf("no AV1 encoder available (libsvtav1 or libaom-av1 required for .avif output)")
			}
		} else if extLower == ".webp" {
			args = append(args, "-c:v", "libwebp")
		}

		args = append(args, dst)

		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		if err == nil {
			return dest, nil
		}
		lastErr = fmt.Errorf("ffmpeg image conversion failed: %s (err: %w)", strings.TrimSpace(string(out)), err)
	}
	return "", lastErr
}

// ConvertVideo converts a video file using ffmpeg with optional GPU hardware acceleration.
func ConvertVideo(ctx context.Context, source, targetExt, codec, hwaccel, outputDir string, av1CRF int) (string, error) {
	if !filepath.IsAbs(source) || strings.Contains(source, "\x00") {
		return "", fmt.Errorf("invalid source path")
	}
	candidates := shared.FFmpegCandidates()
	if len(candidates) == 0 {
		return "", fmt.Errorf("ffmpeg is not installed or not on PATH")
	}
	bin := candidates[0]

	ext, err := validateVideoTargetExt(targetExt)
	if err != nil {
		return "", err
	}

	stem := strings.TrimSuffix(filepath.Base(source), filepath.Ext(source))
	targetDir := filepath.Dir(source)
	if outputDir != "" {
		if err := os.MkdirAll(outputDir, 0755); err != nil {
			return "", fmt.Errorf("creating output directory: %w", err)
		}
		targetDir = outputDir
	}

	dest := uniqueDestination(targetDir, stem, ext)

	if codec == "" {
		codec = "h264"
	}

	encoder, err := getVideoEncoder(ctx, codec, hwaccel)
	if err != nil {
		// If explicit hwaccel failed, fall back to software encoding
		if hwaccel != "" && hwaccel != "auto" {
			slog.Warn("requested hwaccel unavailable, falling back to software", "hwaccel", hwaccel, "codec", codec, "err", err)
			encoder, err = getVideoEncoder(ctx, codec, "")
		}
		if err != nil {
			return "", err
		}
	}

	br := int64(0)
	if strings.Contains(encoder, "av1") {
		br = probeVideoBitrate(ctx, source, bin)
	}

	args := buildVideoCmd(bin, source, dest, encoder, av1CRF, br)
	out, err2 := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err2 != nil {
		// If hardware encoder failed, try software encoder fallback
		swEncoder, swErr := getVideoEncoder(ctx, codec, "")
		if swErr == nil && swEncoder != encoder {
			slog.Warn("hardware video encoder failed during conversion, retrying with software encoder", "hw_encoder", encoder, "sw_encoder", swEncoder, "err", strings.TrimSpace(string(out)))
			argsSw := buildVideoCmd(bin, source, dest, swEncoder, av1CRF, br)
			outSw, errSw := exec.CommandContext(ctx, bin, argsSw...).CombinedOutput()
			if errSw == nil {
				return dest, nil
			}
			return "", fmt.Errorf("ffmpeg error: %s (err: %w)", strings.TrimSpace(string(outSw)), errSw)
		}
		return "", fmt.Errorf("ffmpeg error: %s (err: %w)", strings.TrimSpace(string(out)), err2)
	}

	return dest, nil
}

func buildVideoCmd(bin, source, dest, encoder string, av1CRF int, br int64) []string {
	audioCodec := "aac"
	if strings.ToLower(filepath.Ext(dest)) == ".webm" {
		if ffmpegHasEncoder(context.Background(), bin, "libopus") {
			audioCodec = "libopus"
		} else if ffmpegHasEncoder(context.Background(), bin, "opus") {
			audioCodec = "opus"
		} else {
			audioCodec = "libvorbis"
		}
	}
	args := []string{"-y", "-i", shared.PathForBin(bin, source), "-c:v", encoder, "-c:a", audioCodec}

	isAV1 := strings.Contains(encoder, "av1")
	if isAV1 {
		// AV1 requires even dimensions for YUV 4:2:0
		args = append(args, "-vf", "crop=trunc(iw/2)*2:trunc(ih/2)*2")
	}

	switch encoder {
	case "libsvtav1":
		crf := 35
		if av1CRF >= 10 && av1CRF <= 63 {
			crf = av1CRF
		}
		args = append(args, "-preset", "8", "-crf", fmt.Sprintf("%d", crf))
	case "libaom-av1":
		crf := 35
		if av1CRF >= 10 && av1CRF <= 63 {
			crf = av1CRF
		}
		args = append(args, "-cpu-used", "4", "-crf", fmt.Sprintf("%d", crf))
	case "av1_nvenc", "av1_qsv", "av1_amf", "av1_vaapi":
		args = append(args, "-preset", "fast")
	case "libvpx", "libvpx-vp9":
		crf := 35
		if av1CRF >= 10 && av1CRF <= 63 {
			crf = av1CRF
		}
		args = append(args, "-crf", fmt.Sprintf("%d", crf), "-b:v", "0")
	case "libx265", "hevc_nvenc", "hevc_qsv", "hevc_amf", "hevc_vaapi":
		args = append(args, "-preset", "fast")
	default:
		args = append(args, "-preset", "fast")
	}

	// For AV1, cap output bitrate at 65% of source to guarantee a size reduction.
	if isAV1 && br > 0 {
		maxrate := br * 65 / 100
		args = append(args, "-maxrate", fmt.Sprintf("%d", maxrate),
			"-bufsize", fmt.Sprintf("%d", br*2))
	}

	args = append(args, shared.PathForBin(bin, dest))
	return args
}

// ConvertFile is the high-level converter — routes to image or video handler.
func ConvertFile(ctx context.Context, source, targetExt, codec, hwaccel, outputDir string, av1CRF int) (string, error) {
	if shared.IsImage(source) {
		return ConvertImage(ctx, source, targetExt, outputDir)
	}
	if shared.IsVideo(source) {
		return ConvertVideo(ctx, source, targetExt, codec, hwaccel, outputDir, av1CRF)
	}
	return "", fmt.Errorf("unsupported file type: %s", source)
}

func normaliseTargetExt(ext string) string {
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	return shared.NormaliseExt(ext)
}
