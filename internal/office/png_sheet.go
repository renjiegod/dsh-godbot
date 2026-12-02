package office

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	maxSheetPixels = 32 << 20
	sheetLabelRows = 10
)

type contactSheetReceipt struct {
	File   string `json:"file"`
	Pages  int    `json:"pages"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type pngTile struct {
	name          string
	width, height int
	tileHeight    int
}

func contactSheet(sources []string, output, columns, width string) (contactSheetReceipt, error) {
	if output == "" || len(sources) == 0 {
		return contactSheetReceipt{}, bad("usage", "sheet <png…|dir> -o <contact.png>")
	}
	cols, err := positiveSheetNumber(columns)
	if err != nil {
		return contactSheetReceipt{}, err
	}
	cellWidth, err := positiveSheetNumber(width)
	if err != nil {
		return contactSheetReceipt{}, err
	}
	if cols > maxSheetPixels/cellWidth {
		return contactSheetReceipt{}, bad("args", "contact sheet width exceeds the pixel limit")
	}
	inputs, err := sheetInputs(sources)
	if err != nil {
		return contactSheetReceipt{}, err
	}
	if len(inputs) == 0 {
		return contactSheetReceipt{}, bad("usage", "sheet <png…|dir> -o <contact.png>")
	}
	fullWidth := cols * cellWidth
	tiles := make([]pngTile, 0, len(inputs))
	rowStarts := make([]int, (len(inputs)+cols-1)/cols)
	rowHeight, totalHeight := 0, 0
	for index, name := range inputs {
		cfg, err := sheetPNGConfig(name)
		if err != nil {
			return contactSheetReceipt{}, err
		}
		height := math.Round(float64(cfg.Height) * float64(cellWidth) / float64(cfg.Width))
		if height > float64(maxSheetPixels/fullWidth) {
			return contactSheetReceipt{}, bad("args", "a contact sheet row exceeds the pixel limit")
		}
		tile := pngTile{name: name, width: cfg.Width, height: cfg.Height, tileHeight: max(1, int(height))}
		tiles = append(tiles, tile)
		rowHeight = max(rowHeight, tile.tileHeight)
		if (index+1)%cols == 0 || index+1 == len(inputs) {
			rowStarts[index/cols] = totalHeight
			totalHeight += rowHeight + sheetLabelRows
			if totalHeight > maxSheetPixels/fullWidth {
				return contactSheetReceipt{}, bad("args", "contact sheet exceeds the pixel limit")
			}
			rowHeight = 0
		}
	}
	img := image.NewNRGBA(image.Rect(0, 0, fullWidth, totalHeight))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.NRGBA{R: 255, G: 255, B: 255, A: 255}), image.Point{}, draw.Src)
	for index, tile := range tiles {
		x, y := (index%cols)*cellWidth, rowStarts[index/cols]
		if err := blitPNGTile(img, x, y, cellWidth, tile); err != nil {
			return contactSheetReceipt{}, err
		}
		drawSheetLabel(img, x+2, y+tile.tileHeight+1, index+1)
	}
	if err := writeSheet(output, img); err != nil {
		return contactSheetReceipt{}, err
	}
	return contactSheetReceipt{File: output, Pages: len(tiles), Width: fullWidth, Height: totalHeight}, nil
}

func positiveSheetNumber(text string) (int, error) {
	value := spreadsheetNumber(text)
	if math.IsNaN(value) || value < 1 || value > maxSheetPixels || value != math.Trunc(value) {
		return 0, bad("args", "a contact sheet dimension must be a positive integer")
	}
	return int(value), nil
}

func sheetInputs(sources []string) ([]string, error) {
	var names []string
	for _, source := range sources {
		info, err := os.Stat(source)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			names = append(names, source)
			continue
		}
		entries, err := os.ReadDir(source)
		if err != nil {
			return nil, err
		}
		var members []string
		for _, entry := range entries {
			if strings.EqualFold(filepath.Ext(entry.Name()), ".png") {
				members = append(members, entry.Name())
			}
		}
		slices.SortStableFunc(members, naturalSheetOrder)
		for _, member := range members {
			names = append(names, filepath.Join(source, member))
		}
	}
	if len(names) > maxPackageParts {
		return nil, bad("args", "too many PNG inputs for one contact sheet")
	}
	return names, nil
}

func naturalSheetOrder(a, b string) int {
	originalA, originalB := a, b
	a, b = strings.ToLower(a), strings.ToLower(b)
	for len(a) > 0 && len(b) > 0 {
		if n, m := leadingSheetDigits(a), leadingSheetDigits(b); n > 0 && m > 0 {
			digitsA := strings.TrimLeft(a[:n], "0")
			digitsB := strings.TrimLeft(b[:m], "0")
			switch {
			case len(digitsA) < len(digitsB):
				return -1
			case len(digitsA) > len(digitsB):
				return 1
			case digitsA != digitsB:
				return strings.Compare(digitsA, digitsB)
			}
			a, b = a[n:], b[m:]
		} else {
			if a[0] != b[0] {
				return int(a[0]) - int(b[0])
			}
			a, b = a[1:], b[1:]
		}
	}
	if a != b {
		return strings.Compare(a, b)
	}
	// Use the directory's original roster for equivalent digit sequences.
	if strings.EqualFold(originalA, originalB) {
		return strings.Compare(originalB, originalA)
	}
	return 0
}

func leadingSheetDigits(text string) int {
	n := 0
	for n < len(text) && text[n] >= '0' && text[n] <= '9' {
		n++
	}
	return n
}

func openSheetPNG(name string) (*os.File, error) {
	in, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxArchiveBytes {
		in.Close()
		return nil, bad("png", "contact sheet inputs must be regular PNG files within the input limit")
	}
	return in, nil
}

func sheetPNGConfig(name string) (image.Config, error) {
	in, err := openSheetPNG(name)
	if err != nil {
		return image.Config{}, err
	}
	defer in.Close()
	return sheetPNGSize(in)
}

func sheetPNGSize(in *os.File) (image.Config, error) {
	cfg, err := png.DecodeConfig(io.LimitReader(in, maxArchiveBytes+1))
	if err != nil {
		return image.Config{}, bad("png", "%v", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxSheetPixels/cfg.Height {
		return image.Config{}, bad("png", "PNG dimensions exceed the input pixel limit")
	}
	return cfg, nil
}

func blitPNGTile(out *image.NRGBA, x0, y0, width int, tile pngTile) error {
	file, err := openSheetPNG(tile.name)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxArchiveBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxArchiveBytes {
		return bad("png", "PNG exceeds the input limit")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return bad("png", "%v", err)
	}
	if cfg.Width != tile.width || cfg.Height != tile.height {
		return bad("png", "PNG dimensions changed while reading %s", tile.name)
	}
	source, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return bad("png", "%v", err)
	}
	for y := 0; y < tile.tileHeight; y++ {
		for x := 0; x < width; x++ {
			pixel := color.NRGBAModel.Convert(source.At(x*cfg.Width/width, y*cfg.Height/tile.tileHeight)).(color.NRGBA)
			out.SetNRGBA(x0+x, y0+y, pixel)
		}
	}
	return nil
}

func writeSheet(name string, img image.Image) error {
	parent := filepath.Dir(name)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(parent, ".godbot-contact-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := png.Encode(file, img); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), name)
}

var sheetDigits = [10][7]byte{
	{0x0e, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0e}, {0x04, 0x0c, 0x04, 0x04, 0x04, 0x04, 0x0e},
	{0x0e, 0x11, 0x01, 0x06, 0x08, 0x10, 0x1f}, {0x0e, 0x11, 0x01, 0x06, 0x01, 0x11, 0x0e},
	{0x02, 0x06, 0x0a, 0x12, 0x1f, 0x02, 0x02}, {0x1f, 0x10, 0x1e, 0x01, 0x01, 0x11, 0x0e},
	{0x06, 0x08, 0x10, 0x1e, 0x11, 0x11, 0x0e}, {0x1f, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	{0x0e, 0x11, 0x11, 0x0e, 0x11, 0x11, 0x0e}, {0x0e, 0x11, 0x11, 0x0f, 0x01, 0x02, 0x0c},
}

func drawSheetLabel(out *image.NRGBA, x, y, page int) {
	for _, c := range strconv.Itoa(page) {
		for row, bits := range sheetDigits[c-'0'] {
			for col := range 5 {
				if bits&(0x10>>col) != 0 {
					out.SetNRGBA(x+col, y+row, color.NRGBA{R: 40, G: 40, B: 40, A: 255})
				}
			}
		}
		x += 6
	}
}
