package scanblocks

// join is a Go form of merge_images of PaddleX (paddlex/inference/pipelines/paddleocr_vl/utils.py):
//
//   Copyright (c) 2024 PaddlePaddle Authors. All Rights Reserved.
//   Licensed under the Apache License, Version 2.0 (THIRD_PARTY_NOTICES).
//
// Changed from the original: written in Go; it takes the boxes of one page in place of pictures, so it cuts and joins in one step;
// it refuses a picture over a number of pixels.

import (
	"bytes"
	"image"
	"image/draw"
	"image/png"
)

// cut is the picture of one piece: its box, or its boxes one under the other on white, each placed by the align that joins it to
// what is above. false says that the picture would be over pixels.
func cut(page *image.RGBA, p block, pixels uint64) (image.Image, bool) {
	rect := func(b []int) image.Rectangle { return image.Rect(b[0], b[1], b[2], b[3]) }
	if len(p.Boxes) == 1 {
		return page.SubImage(rect(p.Boxes[0])), true
	}
	// Where each part starts across, found before the canvas is made: a part that is placed moves those above it.
	x := make([]int, len(p.Boxes))
	first := rect(p.Boxes[0])
	width, height := first.Dx(), first.Dy()
	for i := 1; i < len(p.Boxes); i++ {
		r := rect(p.Boxes[i])
		step := max(width, r.Dx())
		var above, own int
		switch p.Aligns[i-1] {
		case "center":
			above, own = (step-width)/2, (step-r.Dx())/2
		case "right":
			above, own = step-width, step-r.Dx()
		}
		for k := range i {
			x[k] += above
		}
		x[i], width = own, step
		height += r.Dy()
		if uint64(height) > pixels { //nolint:gosec // above 0
			return nil, false
		}
	}
	if uint64(width) > pixels/uint64(height) { //nolint:gosec // above 0
		return nil, false
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(out, out.Bounds(), image.White, image.Point{}, draw.Src)
	y := 0
	for i, b := range p.Boxes {
		r := rect(b)
		draw.Draw(out, image.Rect(x[i], y, x[i]+r.Dx(), y+r.Dy()), page, r.Min, draw.Src)
		y += r.Dy()
	}
	return out, true
}

// encode writes the picture of a piece with no loss.
func encode(img image.Image) ([]byte, error) {
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
