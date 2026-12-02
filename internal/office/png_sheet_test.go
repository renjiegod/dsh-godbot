package office

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContactSheetUsesNumericPageOrderAndPreservesPixels(t *testing.T) {
	directory := t.TempDir()
	red := color.NRGBA{R: 176, G: 40, B: 20, A: 88}
	blue := color.NRGBA{R: 33, G: 80, B: 200, A: 255}
	writeColorTile(t, filepath.Join(directory, "page10.PNG"), 1, 2, blue)
	writeColorTile(t, filepath.Join(directory, "page2.png"), 2, 1, red)
	if err := os.WriteFile(filepath.Join(directory, "ignore.txt"), []byte("not an input"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "parent", "sheet.png")
	receipt, err := contactSheet([]string{directory}, dest, "2", "8")
	if err != nil || receipt != (contactSheetReceipt{File: dest, Pages: 2, Width: 16, Height: 26}) {
		t.Fatalf("contact sheet = %+v, %v", receipt, err)
	}
	file, err := os.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	pixels, err := png.Decode(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		x, y int
		want color.NRGBA
	}{
		{0, 0, red},
		{7, 3, red},
		{8, 0, blue},
		{8, 15, blue},
		{0, 5, color.NRGBA{R: 255, G: 255, B: 255, A: 255}},
		{4, 5, color.NRGBA{R: 40, G: 40, B: 40, A: 255}},
	} {
		if got := color.NRGBAModel.Convert(pixels.At(check.x, check.y)); got != check.want {
			t.Fatalf("pixel (%d,%d) = %+v, want %+v", check.x, check.y, got, check.want)
		}
	}
}

func TestContactSheetFailureKeepsPreviousOutput(t *testing.T) {
	directory := t.TempDir()
	dest, badInput := filepath.Join(directory, "sheet.png"), filepath.Join(directory, "source.png")
	for _, file := range []string{dest, badInput} {
		if err := os.WriteFile(file, []byte("fixture bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := contactSheet([]string{badInput}, dest, "2", "8"); err == nil || !strings.Contains(err.Error(), "PNG") {
		t.Fatalf("corrupt input accepted: %v", err)
	}
	if content, err := os.ReadFile(dest); err != nil || string(content) != "fixture bytes" {
		t.Fatalf("failed write replaced an existing result: %q %v", content, err)
	}
}

func writeColorTile(t *testing.T, name string, width, height int, color color.NRGBA) {
	t.Helper()
	im := image.NewNRGBA(image.Rect(0, 0, width, height))
	for x := range width {
		for y := range height {
			im.SetNRGBA(x, y, color)
		}
	}
	file, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := png.Encode(file, im); err != nil {
		t.Fatal(err)
	}
}
