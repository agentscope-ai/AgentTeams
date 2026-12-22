package server

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"sync"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const poseSide = 96

// Clients choose frames locally. 0..2 idle, 3..5 yawn, 6..11 typing,
// 12..15 turn left and 16..19 turn right. Unknown portraits and logos
// use gestures, without assuming the location of their eyes or mouth.
func renderPortrait(source []byte) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 16000000 {
		return nil, fmt.Errorf("invalid portrait")
	}
	img, _, err := image.Decode(bytes.NewReader(source))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	size := min(b.Dx(), b.Dy())
	crop := image.Rect(0, 0, size, size).Add(b.Min.Add(image.Pt((b.Dx()-size)/2, (b.Dy()-size)/2)))
	tile := image.NewRGBA(image.Rect(0, 0, poseSide, poseSide))
	xdraw.CatmullRom.Scale(tile, tile.Bounds(), img, crop, draw.Src, nil)
	sheet := image.NewRGBA(image.Rect(0, 0, 4*poseSide, 5*poseSide))
	for frame := 0; frame < 20; frame++ {
		dx, dy := 0, 0
		switch {
		case frame >= 12:
			dx = (frame % 4) + 1
			if frame < 16 {
				dx = -dx
			}
		case frame >= 6:
			dx = []int{-1, 0, 1, 2, 1, 0}[frame-6]
			dy = []int{0, 2, 1, 3, 2, 0}[frame-6]
		case frame >= 3:
			dy = 3 - frame
		default:
			dy = frame
		}
		for y := 0; y < poseSide; y++ {
			for x := 0; x < poseSide; x++ {
				c := tile.RGBAAt(max(0, min(poseSide-1, x-dx)), max(0, min(poseSide-1, y-dy)))
				sheet.SetRGBA(frame%4*poseSide+x, frame/4*poseSide+y, c)
			}
		}
	}
	art, err := avatarAssets.ReadFile("avatarassets/gestures.png")
	if err != nil {
		return nil, err
	}
	overlay, err := png.Decode(bytes.NewReader(art))
	if err != nil {
		return nil, err
	}
	draw.Draw(sheet, sheet.Bounds(), overlay, image.Point{}, draw.Over)
	var out bytes.Buffer
	err = png.Encode(&out, sheet)
	return out.Bytes(), err
}

// Bound concurrent decodes and coalesce identical requests. Each agent has
// one replaceable disk entry. Changing the source invalidates it immediately.
var poseLocks [2]sync.Mutex

func portraitSheet(path string, source []byte) ([]byte, error) {
	sum := sha256.Sum256(source)
	if key := avatarPoses[sum]; key != "" {
		return avatarAssets.ReadFile("avatarassets/poses/" + key + ".png")
	}
	mu := &poseLocks[int(sum[0])%len(poseLocks)]
	mu.Lock()
	defer mu.Unlock()
	cache := path + ".poses-v2"
	if saved, err := os.ReadFile(cache); err == nil && len(saved) > 32 && bytes.Equal(saved[:32], sum[:]) {
		return saved[32:], nil
	}
	data, err := renderPortrait(source)
	if err != nil {
		return nil, err
	}
	// An upload can race a render. Keep newer entries and allow playback on
	// read-only deployments even when the cache cannot be written.
	if current, e := os.ReadFile(path); e == nil && bytes.Equal(current, source) {
		_ = storeAvatar(cache, append(sum[:], data...))
	}
	return data, nil
}
