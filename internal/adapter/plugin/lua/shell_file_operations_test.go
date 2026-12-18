package lua

import (
	lua "github.com/yuin/gopher-lua"
	"testing"
)

func TestFilePipelineObservationBoundaries(t *testing.T) {
	for _, tt := range []struct {
		cmd  string
		want int
	}{
		{"F=logs/a.txt; inspect -n \"$F\" | shorten -w80", 1},
		{"build && inspect -n logs/a.txt | shorten -w80", 0},
		{"exit 0; inspect -n logs/a.txt | shorten -w80", 0},
		{"inspect -n logs/a.txt logs/b.txt | shorten -w80", 0},
		{"inspect -n logs/a.txt | shorten -w80 > report.txt", 0},
		{"show() { inspect -n logs/a.txt | shorten -w80; }", 0},
		{"inspect -n logs/a.txt | shorten -w80 &", 0},
		{"sed -n 1,50p logs/a.txt", 0},
		{"nl -ba logs/a.txt | sed -n 10,40p", 0},
		{"nl -ba logs/a.txt | sed -n 10,40p | cut -c1-120", 0},
		{"head -n 80 logs/a.txt | tail -n 30", 0},
		{"cat logs/a.txt | head -n 40", 0},
		{"grep -nE needle logs/a.txt | cut -c1-80", 1},
	} {
		t.Run(tt.cmd, func(t *testing.T) {
			l := lua.NewState()
			defer l.Close()
			l.Push(lua.LString(tt.cmd))
			if shellFileOperations(l) != 1 {
				t.Fatal("missing observation list")
			}
			if n := l.Get(-1).(*lua.LTable).Len(); n != tt.want {
				t.Errorf("got %d observations, want %d", n, tt.want)
			}
		})
	}
}
