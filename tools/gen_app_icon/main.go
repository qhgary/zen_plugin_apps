// 生成 zen_mobile APK 启动图标。
//
// 唯一素材源是 applications/icon.png（正方形、纯色背景 + 前景图案）。本工具在
// 构建期把它转成 Android 启动图标资源，落到 app/src/main/res：
//
//   - mipmap-<密度>/ic_launcher.png           legacy 图标（API < 26），整图缩放
//   - mipmap-<密度>/ic_launcher_foreground.png 自适应前景（108dp 画布；默认整图
//     映射保持素材构图，内容超出安全圆时
//     自动缩进安全区；背景已抠除）
//
// 背景色不在这里画：mipmap-anydpi-v26/ic_launcher.xml 的 <background> 继续引用
// colors.xml 的 ic_launcher_background（#6200EE），与 icon.png 的背景一致。
//
// 背景抠除用色键：底色取素材中出现次数最多的不透明颜色（要求纯色背景），图案
// 边缘的抗锯齿过渡色按比例变成半透明，保证缩放后边缘干净。
package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
)

type density struct {
	name   string
	legacy int // legacy 启动图标边长（48/72/96/144/192）
	canvas int // 自适应画布边长 = 108dp × 密度倍率
}

var densities = []density{
	{"mdpi", 48, 108},
	{"hdpi", 72, 162},
	{"xhdpi", 96, 216},
	{"xxhdpi", 144, 324},
	{"xxxhdpi", 192, 432},
}

// 与构建脚本一致：终端直连时 [INFO]绿 / [WARN]黄 / [ERROR]红；重定向或
// Windows（build.bat 侧）保持纯文本，避免日志文件混入 ANSI 转义。
var (
	colorOut = isTerminal(os.Stdout) && runtime.GOOS != "windows"
	colorErr = isTerminal(os.Stderr) && runtime.GOOS != "windows"
)

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func levelTag(enabled bool, level, ansi string) string {
	if enabled {
		return "\x1b[" + ansi + "m" + level + "\x1b[0m"
	}
	return level
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: gen_app_icon <src.png> <res-dir>")
		os.Exit(2)
	}
	srcPath, resDir := os.Args[1], os.Args[2]

	src, err := loadPNG(srcPath)
	if err != nil {
		fail("load %s: %v", srcPath, err)
	}

	// 逐文件与现有内容比对：素材没变就一个字节都不写（保住 mtime，
	// 下游增量门也不会因为“重新生成过”而误判）。
	written, skipped := 0, 0
	var warnings []string
	for _, d := range densities {
		dir := filepath.Join(resDir, "mipmap-"+d.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fail("mkdir %s: %v", dir, err)
		}
		fgImg, warn := adaptiveForeground(src, d.canvas)
		if warn != "" {
			warnings = append(warnings, fmt.Sprintf("mipmap-%s: %s", d.name, warn))
		}
		targets := []struct {
			path string
			img  image.Image
		}{
			{filepath.Join(dir, "ic_launcher.png"), scale(src, d.legacy)},
			{filepath.Join(dir, "ic_launcher_foreground.png"), fgImg},
		}
		for _, t := range targets {
			var buf bytes.Buffer
			if err := png.Encode(&buf, t.img); err != nil {
				fail("encode %s: %v", t.path, err)
			}
			old, err := os.ReadFile(t.path)
			if err == nil && bytes.Equal(old, buf.Bytes()) {
				skipped++
				continue
			}
			if err := os.WriteFile(t.path, buf.Bytes(), 0o644); err != nil {
				fail("write %s: %v", t.path, err)
			}
			written++
		}
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "%s %s\n", levelTag(colorErr, "[WARN]", "33"), w)
	}
	if written == 0 {
		// 与构建脚本日志统一为 [INFO]/[WARN]/[ERROR]：素材没变就一句话，
		// 不报文件数细节（增量门本身已保证逐文件字节一致）。
		fmt.Printf("%s app icon unchanged\n", levelTag(colorOut, "[OK]", "32"))
	} else {
		fmt.Printf("%s app icon updated\n", levelTag(colorOut, "[OK]", "32"))
	}
}

func fail(format string, args ...interface{}) {
	fmt.Fprint(os.Stderr, levelTag(colorErr, "[ERROR]", "31")+" ")
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func loadPNG(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("decode png: %w", err)
	}
	return img, nil
}

// safeSide 返回自适应前景的安全区直径：108dp 画布中图案区 66dp。
func safeSide(canvas int) int {
	return (canvas*66 + 54) / 108
}

// adaptiveForeground 生成自适应前景。
//
// 默认策略：素材本身就是完整构图（背景+图案），把它整图等比映射到 108dp 画布，
// 图案位置/大小与素材设计一致——只要内容落在安全圆（中央 66dp）内，视觉就与
// 直接展示素材完全相同。
//
// 兼容策略：若内容 bbox 超出安全圆（贴边构图的素材），退化为把内容 bbox
// 等比缩进安全区并居中，同时返回警告文本（launcher 的圆形遮罩会裁掉外环，
// 贴边内容不处理就会缺角）。
func adaptiveForeground(src image.Image, canvas int) (*image.RGBA, string) {
	keyed := keyOutBackground(src)
	bbox := opaqueBBox(keyed)
	if !bboxFitsSafeZone(bbox, keyed.Bounds().Dx(), canvas) {
		warn := fmt.Sprintf("内容 bbox %v 超出安全圆，已缩进安全区（图案会比素材小）", bbox)
		return fitBBoxIntoSafeZone(keyed, bbox, canvas), warn
	}
	return scale(keyed, canvas), ""
}

// opaqueBBox 返回 alpha 非零区域的包围盒。
func opaqueBBox(img *image.RGBA) image.Rectangle {
	b := img.Bounds()
	minX, minY := b.Max.X, b.Max.Y
	maxX, maxY := b.Min.X-1, b.Min.Y-1
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if img.RGBAAt(x, y).A > 8 {
				if x < minX {
					minX = x
				}
				if y < minY {
					minY = y
				}
				if x > maxX {
					maxX = x
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX < minX {
		return image.Rect(0, 0, 0, 0)
	}
	return image.Rect(minX, minY, maxX+1, maxY+1)
}

// bboxFitsSafeZone 把素材坐标系的 bbox 映射到画布后，判断四角是否都落在
// 以画布中心为心、33dp 半径的安全圆内。
func bboxFitsSafeZone(bbox image.Rectangle, srcSize, canvas int) bool {
	cx := float64(canvas) / 2
	cy := float64(canvas) / 2
	r := float64(canvas) * 33.0 / 108.0
	f := float64(canvas) / float64(srcSize)
	for _, p := range [][2]float64{
		{float64(bbox.Min.X) * f, float64(bbox.Min.Y) * f},
		{float64(bbox.Max.X) * f, float64(bbox.Min.Y) * f},
		{float64(bbox.Min.X) * f, float64(bbox.Max.Y) * f},
		{float64(bbox.Max.X) * f, float64(bbox.Max.Y) * f},
	} {
		dx := p[0] - cx
		dy := p[1] - cy
		if math.Hypot(dx, dy) > r+1 {
			return false
		}
	}
	return true
}

// fitBBoxIntoSafeZone 把内容 bbox 等比缩进安全区并居中。
func fitBBoxIntoSafeZone(keyed *image.RGBA, bbox image.Rectangle, canvas int) *image.RGBA {
	side := safeSide(canvas)
	bw := float64(bbox.Dx())
	bh := float64(bbox.Dy())
	factor := float64(side) / math.Max(bw, bh)
	tw := int(math.Round(bw * factor))
	th := int(math.Round(bh * factor))

	out := image.NewRGBA(image.Rect(0, 0, canvas, canvas))
	offX := (canvas - tw) / 2
	offY := (canvas - th) / 2
	for y := 0; y < th; y++ {
		sy := int(math.Round(float64(y) / factor))
		for x := 0; x < tw; x++ {
			sx := int(math.Round(float64(x) / factor))
			c := keyed.RGBAAt(clamp(sx, bbox.Min.X, bbox.Max.X-1), clamp(sy, bbox.Min.Y, bbox.Max.Y-1))
			if c.A == 0 {
				continue
			}
			out.SetRGBA(offX+x, offY+y, c)
		}
	}
	return out
}

// scale 双线性缩放到 size×size，在预乘alpha空间插值（含透明像素时边缘才干净）。
func scale(src image.Image, size int) *image.RGBA {
	sb := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	clampX := func(v int) int { return clamp(v, sb.Min.X, sb.Max.X-1) }
	clampY := func(v int) int { return clamp(v, sb.Min.Y, sb.Max.Y-1) }
	for y := 0; y < size; y++ {
		sy := (float64(y)+0.5)*float64(sb.Dy())/float64(size) - 0.5
		fy0 := math.Floor(sy)
		wy := sy - fy0
		y0 := clampY(int(fy0))
		y1 := clampY(int(fy0) + 1)
		for x := 0; x < size; x++ {
			sx := (float64(x)+0.5)*float64(sb.Dx())/float64(size) - 0.5
			fx0 := math.Floor(sx)
			wx := sx - fx0
			x0 := clampX(int(fx0))
			x1 := clampX(int(fx0) + 1)

			c00 := premul(src.At(x0, y0))
			c10 := premul(src.At(x1, y0))
			c01 := premul(src.At(x0, y1))
			c11 := premul(src.At(x1, y1))

			topR := lerp(c00.r, c10.r, wx)
			topG := lerp(c00.g, c10.g, wx)
			topB := lerp(c00.b, c10.b, wx)
			topA := lerp(c00.a, c10.a, wx)
			botR := lerp(c01.r, c11.r, wx)
			botG := lerp(c01.g, c11.g, wx)
			botB := lerp(c01.b, c11.b, wx)
			botA := lerp(c01.a, c11.a, wx)

			dst.SetRGBA(x, y, color.RGBA{
				R: uint8((lerp(topR, botR, wy))*255 + 0.5),
				G: uint8((lerp(topG, botG, wy))*255 + 0.5),
				B: uint8((lerp(topB, botB, wy))*255 + 0.5),
				A: uint8((lerp(topA, botA, wy))*255 + 0.5),
			})
		}
	}
	return dst
}

// detectBackground 取素材中不透明像素里出现次数最多的颜色作为底色
// （不能直接取某个固定角：圆角/透明边的素材四角可能是透明的）。
func detectBackground(src image.Image) color.NRGBA {
	b := src.Bounds()
	counts := make(map[color.RGBA]int)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			// 用非预乘（直）色比较，否则半透明的抗锯齿像素会被当成前景。
			c := color.NRGBAModel.Convert(src.At(x, y)).(color.NRGBA)
			if c.A < 200 {
				continue
			}
			counts[color.RGBA{R: c.R, G: c.G, B: c.B, A: c.A}]++
		}
	}
	var bg color.NRGBA
	best := -1
	for c, n := range counts {
		if n > best {
			best = n
			bg = color.NRGBA{R: c.R, G: c.G, B: c.B, A: c.A}
		}
	}
	return bg
}

// keyOutBackground 以上一步识别出的底色做色键：底色变全透明，前景保留原色，
// 过渡的抗锯齿像素按与底色的偏差变成半透明。
func keyOutBackground(src image.Image) *image.RGBA {
	b := src.Bounds()
	bg := detectBackground(src)
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := color.NRGBAModel.Convert(src.At(x, y)).(color.NRGBA)
			diff := maxChannelDiff(c, bg)
			alpha := 0.0
			if diff > 6 {
				alpha = float64(diff-6) / 34.0
				if alpha > 1 {
					alpha = 1
				}
			}
			a := uint8((float64(c.A)/255.0*alpha)*255.0 + 0.5)
			pm := color.RGBAModel.Convert(color.NRGBA{R: c.R, G: c.G, B: c.B, A: a}).(color.RGBA)
			dst.SetRGBA(x-b.Min.X, y-b.Min.Y, pm)
		}
	}
	return dst
}

type premulColor struct{ r, g, b, a float64 } // 预乘 alpha，各通道 0..1

func premul(c color.Color) premulColor {
	r, g, b, a := c.RGBA() // 16bit, 预乘
	return premulColor{
		r: float64(r) / 65535.0,
		g: float64(g) / 65535.0,
		b: float64(b) / 65535.0,
		a: float64(a) / 65535.0,
	}
}

func lerp(a, b, t float64) float64 {
	return a + (b-a)*t
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxChannelDiff(a, b color.NRGBA) int {
	m := abs(int(a.R) - int(b.R))
	if d := abs(int(a.G) - int(b.G)); d > m {
		m = d
	}
	if d := abs(int(a.B) - int(b.B)); d > m {
		m = d
	}
	return m
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
