// mkico 把一张 PNG 图标裁掉白边后生成多尺寸 Windows ICO（256 用 PNG，其余用 BMP/DIB）
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Println("用法: mkico <in.png> <out.ico>")
		os.Exit(1)
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		panic(err)
	}
	defer f.Close()
	src, _, err := image.Decode(f)
	if err != nil {
		panic(err)
	}

	// 裁掉白边
	b := src.Bounds()
	minX, minY, maxX, maxY := b.Max.X, b.Max.Y, -1, -1
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := color.NRGBAModel.Convert(src.At(x, y)).(color.NRGBA)
			if c.A > 16 && (c.R < 242 || c.G < 242 || c.B < 242) {
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX < 0 {
		minX, minY, maxX, maxY = b.Min.X, b.Min.Y, b.Max.X-1, b.Max.Y-1
	}
	// 向外扩一点并方形化
	pad := (maxX - minX) / 60
	minX -= pad
	minY -= pad
	maxX += pad
	maxY += pad
	cx, cy := (minX+maxX)/2, (minY+maxY)/2
	side := max(maxX-minX, maxY-minY)
	rect := image.Rect(cx-side/2, cy-side/2, cx-side/2+side, cy-side/2+side)

	sizes := []int{16, 24, 32, 48, 64, 128, 256}
	entries := make([][]byte, len(sizes))
	for i, s := range sizes {
		img := resizeArea(src, rect, s)
		if s >= 256 {
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				panic(err)
			}
			entries[i] = buf.Bytes()
		} else {
			entries[i] = bmpIconData(img)
		}
	}

	// 组装 ICO
	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint16(0)) // reserved
	_ = binary.Write(&out, binary.LittleEndian, uint16(1)) // type icon
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(sizes)))
	offset := 6 + 16*len(sizes)
	for i, s := range sizes {
		w := byte(s)
		if s >= 256 {
			w = 0
		}
		out.WriteByte(w)
		out.WriteByte(w)
		out.WriteByte(0) // color count
		out.WriteByte(0) // reserved
		_ = binary.Write(&out, binary.LittleEndian, uint16(1))
		_ = binary.Write(&out, binary.LittleEndian, uint16(32))
		_ = binary.Write(&out, binary.LittleEndian, uint32(len(entries[i])))
		_ = binary.Write(&out, binary.LittleEndian, uint32(offset))
		offset += len(entries[i])
	}
	for _, e := range entries {
		out.Write(e)
	}
	if err := os.WriteFile(os.Args[2], out.Bytes(), 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("wrote %s (%d bytes, sizes %v)\n", os.Args[2], out.Len(), sizes)
}

// resizeArea 面积平均缩放，返回 size×size 的 NRGBA 图
func resizeArea(src image.Image, rect image.Rectangle, size int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	sw := float64(rect.Dx()) / float64(size)
	sh := float64(rect.Dy()) / float64(size)
	b := src.Bounds()
	for dy := 0; dy < size; dy++ {
		y0 := int(float64(dy) * sh)
		y1 := int(float64(dy+1) * sh)
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for dx := 0; dx < size; dx++ {
			x0 := int(float64(dx) * sw)
			x1 := int(float64(dx+1) * sw)
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var sr, sg, sb, sa, cnt float64
			for y := y0; y < y1; y++ {
				sy := rect.Min.Y + y
				if sy < b.Min.Y || sy >= b.Max.Y {
					continue
				}
				for x := x0; x < x1; x++ {
					sx := rect.Min.X + x
					if sx < b.Min.X || sx >= b.Max.X {
						continue
					}
					c := color.NRGBAModel.Convert(src.At(sx, sy)).(color.NRGBA)
					a := float64(c.A) / 255
					sr += float64(c.R) * a
					sg += float64(c.G) * a
					sb += float64(c.B) * a
					sa += a
					cnt++
				}
			}
			if cnt == 0 || sa == 0 {
				continue
			}
			dst.SetNRGBA(dx, dy, color.NRGBA{
				R: uint8(sr / sa),
				G: uint8(sg / sa),
				B: uint8(sb / sa),
				A: uint8(255 * sa / cnt),
			})
		}
	}
	return dst
}

// bmpIconData 生成 ICO 里的 32 位 BMP 条目（BITMAPINFOHEADER + 像素 + AND 掩码）
func bmpIconData(img *image.NRGBA) []byte {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	var buf bytes.Buffer
	hdr := make([]byte, 40)
	binary.LittleEndian.PutUint32(hdr[0:], 40)
	binary.LittleEndian.PutUint32(hdr[4:], uint32(w))
	binary.LittleEndian.PutUint32(hdr[8:], uint32(h*2))
	binary.LittleEndian.PutUint16(hdr[12:], 1)
	binary.LittleEndian.PutUint16(hdr[14:], 32)
	binary.LittleEndian.PutUint32(hdr[20:], uint32(w*h*4))
	buf.Write(hdr)
	// 像素：自下而上 BGRA
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := img.NRGBAAt(x, y)
			buf.Write([]byte{c.B, c.G, c.R, c.A})
		}
	}
	// AND 掩码：每行按 4 字节对齐，全 0（由 alpha 控制透明）
	rowBytes := ((w + 31) / 32) * 4
	mask := make([]byte, rowBytes*h)
	buf.Write(mask)
	return buf.Bytes()
}