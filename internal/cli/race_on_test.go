//go:build race

package cli

// raceEnabled 為 true 時不檢查耗時上限：race detector 會讓程式慢數倍，上限只在一般執行時有意義。
const raceEnabled = true
