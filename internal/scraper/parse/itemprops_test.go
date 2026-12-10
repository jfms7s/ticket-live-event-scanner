package parse

import (
	"reflect"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// TestExtractItempropsFallbacks pins every attribute/text fallback of the
// itemprop extraction, including nested-item handling.
func TestExtractItempropsFallbacks(t *testing.T) {
	tests := []struct {
		name string
		html string
		want map[string]string
	}{
		{"url from href", `<a itemprop="url" href="/evento/x-1"></a>`, map[string]string{"url": "/evento/x-1"}},
		{"url without href", `<a itemprop="url"></a>`, map[string]string{}},
		{"image prefers data-src-original", `<img itemprop="image" src="/blank.png" data-src-original="/real.jpg" content="/c.jpg">`, map[string]string{"image": "/real.jpg"}},
		{"image falls back to src", `<img itemprop="image" src="/s.jpg" content="/c.jpg">`, map[string]string{"image": "/s.jpg"}},
		{"image falls back to content", `<meta itemprop="image" content="/c.jpg">`, map[string]string{"image": "/c.jpg"}},
		{"image with nothing", `<img itemprop="image">`, map[string]string{}},
		{"startDate from content", `<span itemprop="startDate" content="2026-08-22" data-date="x">t</span>`, map[string]string{"startDate": "2026-08-22"}},
		{"startDate falls back to data-date", `<span itemprop="startDate" data-date="2026-09-01">t</span>`, map[string]string{"startDate": "2026-09-01"}},
		{"startDate with nothing", `<span itemprop="startDate">t</span>`, map[string]string{}},
		{"name from content", `<h3 itemprop="name" content="C">T</h3>`, map[string]string{"name": "C"}},
		{"name falls back to trimmed text", `<h3 itemprop="name">  T  </h3>`, map[string]string{"name": "T"}},
		{"name empty", `<h3 itemprop="name">  </h3>`, map[string]string{}},
		{"location from content", `<span itemprop="location" content="C">T</span>`, map[string]string{"location": "C"}},
		{"location text", `<span itemprop="location"> Venue </span>`, map[string]string{"location": "Venue"}},
		{"location empty", `<span itemprop="location"> </span>`, map[string]string{}},
		{
			"location nested place uses its own name",
			`<div itemprop="location" itemscope><span itemprop="name">Venue</span><span itemprop="address">Street</span></div>`,
			map[string]string{"location": "Venue"},
		},
		{
			"location nested place with content name",
			`<div itemprop="location" itemscope><meta itemprop="name" content="Meta Venue"></div>`,
			map[string]string{"location": "Meta Venue"},
		},
		{
			"location nested place without name",
			`<div itemprop="location" itemscope><span itemprop="address">Street</span></div>`,
			map[string]string{},
		},
		{"unknown itemprop ignored", `<span itemprop="other">x</span>`, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := html.Parse(strings.NewReader("<html><body>" + tt.html + "</body></html>"))
			if err != nil {
				t.Fatal(err)
			}
			if got := extractItemprops(doc); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("props = %v, want %v", got, tt.want)
			}
		})
	}
}
