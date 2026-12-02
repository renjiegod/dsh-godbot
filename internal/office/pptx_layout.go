package office

import (
	"fmt"
	"io"
	"math"
)

const layoutNote = "Text overflowing inside a box still needs a render to see."

type layoutReport struct {
	Findings       []any    `json:"findings"`
	AutofitApplied []string `json:"autofitApplied"`
	Note           string   `json:"note"`
	File           string   `json:"file,omitempty"`
}

func (report layoutReport) hasFindings() bool { return len(report.Findings) != 0 }

func (report layoutReport) printFindings(w io.Writer) {
	// The frozen plain formatter reads package part/message fields.
	// Presentation layout findings carry geometry instead.
	for range report.Findings {
		fmt.Fprintln(w, "undefined: undefined")
	}
}

type offSlideFinding struct {
	Slide int      `json:"slide"`
	Rule  string   `json:"rule"`
	Shape *string  `json:"shape,omitempty"`
	Box   slideBox `json:"box"`
}

type overlapFinding struct {
	Slide          int        `json:"slide"`
	Rule           string     `json:"rule"`
	Shapes         [2]*string `json:"shapes"`
	Area           *float64   `json:"area"`
	ShareOfSmaller *float64   `json:"shareOfSmaller"`
}

func pptxLayout(pkg *documentPackage, filter []string) (layoutReport, error) {
	inventory, err := pptxInventory(pkg, filter)
	if err != nil {
		return layoutReport{}, err
	}
	report := layoutReport{Findings: []any{}, AutofitApplied: []string{}, Note: layoutNote}
	canvas := inventory.SlideSize
	for _, raw := range inventory.Slides {
		slide, ok := raw.(slideDescription)
		if !ok {
			continue
		}
		var text []slideShape
		for _, shape := range slide.Shapes {
			if shape.Box == nil {
				continue
			}
			x, y := coordinateOrNaN(shape.Box.X), coordinateOrNaN(shape.Box.Y)
			w, h := coordinateOrNaN(shape.Box.W), coordinateOrNaN(shape.Box.H)
			if x < 0 || y < 0 || x+w > coordinateOrNaN(canvas.CX)+.01 || y+h > coordinateOrNaN(canvas.CY)+.01 {
				report.Findings = append(report.Findings, offSlideFinding{Slide: slide.Position, Rule: "off-slide", Shape: shape.Name, Box: *shape.Box})
			}
			if len(shape.Text) != 0 {
				text = append(text, shape)
			}
		}
		// Bound per-slide comparisons independently of compressed package size.
		const maxComparisons = 1 << 20
		if pairs := int64(len(text)) * int64(len(text)-1) / 2; pairs > maxComparisons {
			return layoutReport{}, bad("args", "slide %d has too many text shapes to compare", slide.Position)
		}
		for i, a := range text {
			for _, b := range text[i+1:] {
				aw, ah, bw, bh := coordinateOrNaN(a.Box.W), coordinateOrNaN(a.Box.H), coordinateOrNaN(b.Box.W), coordinateOrNaN(b.Box.H)
				dx := overlapExtent(a.Box.X, b.Box.X, aw, bw)
				dy := overlapExtent(a.Box.Y, b.Box.Y, ah, bh)
				area := dx * dy
				if area <= 0 {
					continue
				}
				report.Findings = append(report.Findings, overlapFinding{
					Slide: slide.Position, Rule: "overlap", Shapes: [2]*string{a.Name, b.Name},
					Area: roundedHundredth(area), ShareOfSmaller: roundedHundredth(area / math.Min(aw*ah, bw*bh)),
				})
			}
		}
	}
	return report, nil
}

func overlapExtent(a, b *float64, aw, bw float64) float64 {
	ax, bx := coordinateOrNaN(a), coordinateOrNaN(b)
	return math.Max(0, math.Min(ax+aw, bx+bw)-math.Max(ax, bx))
}

func coordinateOrNaN(value *float64) float64 {
	if value == nil {
		return math.NaN()
	}
	return *value
}
