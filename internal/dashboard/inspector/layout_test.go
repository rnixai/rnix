package inspector

import "testing"

func TestContentHeight(t *testing.T) {
	for _, c := range []struct{ available, chrome, want int }{
		{36, 5, 31},
		{14, 3, 11},
		{5, 5, 1},
		{3, 5, 1},
		{-5, 5, 1},
	} {
		if got := ContentHeight(c.available, c.chrome); got != c.want {
			t.Errorf("ContentHeight(%d, %d) = %d, want %d", c.available, c.chrome, got, c.want)
		}
	}
}
