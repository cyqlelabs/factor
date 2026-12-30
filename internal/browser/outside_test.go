//go:build !nobrowser

package browser

import (
	"slices"
	"testing"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Everything that reads a page back says where the text is from. The two that
// do not are the ones whose text is Factor's own.
func TestPagesAreLabelledAsOutside(t *testing.T) {
	suite, closeFn := NewTools(config.BrowserConfig{}, t.TempDir(), nil)
	defer closeFn()
	suite = append(suite, &runTool{})
	for _, tool := range suite {
		own := slices.Contains([]string{"browser_screenshot", "browser_upload"}, tool.Name())
		if tools.IsOutside(tool) == own {
			t.Errorf("%s: labelled = %v", tool.Name(), !own)
		}
	}
}
