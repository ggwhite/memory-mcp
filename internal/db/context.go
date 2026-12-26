package db

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// ContextOptions 摘要查詢參數。Project 有值且 Type 為空時輸出專案分段索引。
type ContextOptions struct {
	Type    string
	Project string
	Limit   int
	Full    bool
}

const (
	contextSnippetRunes   = 120
	contextBudgetRunes    = 6000
	personalProjectPrefix = "personal-"
	homeProject           = "home"
	contextFooter         = "全文用 memory_get(ids)，前後脈絡用 memory_timeline(id)。"
)

// Context 產生 bounded 的記憶摘要。
func (d *DB) Context(opts ContextOptions) (string, error) {
	if opts.Project != "" && opts.Type == "" {
		return d.projectContext(opts.Project)
	}
	var f filter
	f.addIf("m.type = ?", opts.Type)
	f.addIf("m.project = ?", opts.Project)
	if opts.Limit <= 0 {
		opts.Limit = 20
	}
	memories, err := d.queryMemories("context", f.where()+newestFirst+` LIMIT ?`, append(f.args, opts.Limit)...)
	if err != nil {
		return "", err
	}
	if len(memories) == 0 {
		return "No memories stored yet.", nil
	}
	header := fmt.Sprintf("## Memories (%d entries)\n\n", len(memories))
	if opts.Full {
		return header + fullContext(memories), nil
	}
	lines := make([]string, len(memories))
	for i, m := range memories {
		lines[i] = CompactLine(m, contextSnippetRunes, true) + "\n"
	}
	return withFooter(header + strings.Join(lines, "")), nil
}

// fullContext 舊版依 type 分組的全文格式。
func fullContext(memories []Memory) string {
	var types []string
	for _, m := range memories {
		types = append(types, m.Type)
	}
	var sections []contextSection
	for _, typ := range uniq(types) {
		var lines []string
		for _, m := range memories {
			if m.Type != typ {
				continue
			}
			line := fmt.Sprintf("- #%d %s", m.ID, m.Content)
			if m.Tags != "" {
				line += fmt.Sprintf(" [%s]", m.Tags)
			}
			lines = append(lines, line)
		}
		sections = append(sections, contextSection{fmt.Sprintf("### %s (%d)", typ, len(lines)), lines})
	}
	return renderSections("", sections)
}

type contextSection struct {
	title string
	lines []string
}

// projectContext 專案索引，段落依序為：全域 observations、專案 observations、全域 feedback、
// 專案 mental models、專案 feedback、專案 summary、專案其他記憶。
// 段落順序即裁切優先序（fitBudget 從最後一段裁起）：其他記憶最先被裁，接著 summary、專案 feedback，
// 再來才是 mental models，observations 與全域 feedback 最後才被裁。mental model 是整理過的答案，
// 所以排在原始 summary 與 feedback 之前；只列出已 build（answer 非空）的 model。
// personal- 開頭的 project 是個人記憶，home 是家目錄的雜項 session，兩者都不注入專案段。
// active observation 的證據記憶不再以原始行出現；各段查詢多取「被隱藏筆數」再裁回原上限，
// 讓隱藏的證據不佔名額。沒有 active observation 與已 build 的 mental model 時，輸出與加入兩者之前逐 byte 相同。
func (d *DB) projectContext(project string) (string, error) {
	seen := make(map[int64]bool)
	var firstErr error
	keep := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = fmt.Errorf("context: %w", err)
		}
	}
	observations := func(project string, limit int) (lines []string) {
		// 證據多的優先。
		obs, err := d.queryObservations(
			` WHERE project = ? AND active = 1 ORDER BY proof_count DESC, id DESC LIMIT ?`, project, limit)
		keep(err)
		for _, o := range obs {
			lines = append(lines, ObservationLine(o, contextSnippetRunes))
			for _, id := range o.Evidence {
				seen[id] = true
			}
		}
		return lines
	}
	hidden := 0
	memories := func(project string, limit int, types string) (lines []string) {
		ms, err := d.queryMemories("memories",
			` WHERE m.project = ? AND m.type IN (`+types+`)`+newestFirst+` LIMIT ?`, project, limit+hidden)
		keep(err)
		for _, m := range ms {
			if !seen[m.ID] && len(lines) < limit {
				seen[m.ID] = true
				lines = append(lines, CompactLine(m, contextSnippetRunes, false))
			}
		}
		return lines
	}

	includeProject := !strings.HasPrefix(project, personalProjectPrefix) && project != homeProject
	sections := []contextSection{{"### 全域 observations", observations("global", 10)}}
	if includeProject && project != "global" {
		sections = append(sections, contextSection{"### " + project + " observations", observations(project, 20)})
	}
	hidden = len(seen)
	sections = append(sections, contextSection{"### 全域 feedback", memories("global", 10, "'feedback'")})
	if includeProject {
		models, err := d.queryMentalModels(` WHERE project = ? AND answer != '' ORDER BY id LIMIT 10`, project)
		keep(err)
		sections = append(sections,
			contextSection{"### " + project + " mental models", mentalModelLines(models, contextSnippetRunes)},
			contextSection{"### " + project + " feedback", memories(project, 20, "'feedback'")},
			contextSection{"### " + project + " summary", memories(project, 3, "'summary'")},
			contextSection{"### " + project + " 其他記憶", memories(project, 10, "'til','knowledge'")})
	}
	if firstErr != nil {
		return "", firstErr
	}
	if !slices.ContainsFunc(sections, func(s contextSection) bool { return len(s.lines) > 0 }) {
		return "", nil
	}
	header := fmt.Sprintf("## Memory context（project: %s）\n\n", project)
	return withFooter(fitBudget(header, sections, contextBudgetRunes)), nil
}

// fitBudget 從最後一個非空段落的尾端逐行刪除，直到內容不超過 budget rune。
func fitBudget(header string, sections []contextSection, budget int) string {
	for {
		body := renderSections(header, sections)
		last := len(sections) - 1
		for last >= 0 && len(sections[last].lines) == 0 {
			last--
		}
		if last < 0 || utf8.RuneCountInString(body) <= budget {
			return body
		}
		sections[last].lines = sections[last].lines[:len(sections[last].lines)-1]
	}
}

// renderSections 輸出 header 與每個非空段落（標題、各行、一個空行）。
func renderSections(header string, sections []contextSection) string {
	var b strings.Builder
	b.WriteString(header)
	for _, s := range sections {
		if len(s.lines) > 0 {
			b.WriteString(s.title + "\n" + strings.Join(s.lines, "\n") + "\n\n")
		}
	}
	return b.String()
}

func withFooter(body string) string {
	s := body + contextFooter + "\n"
	return s + fmt.Sprintf("(約 %d tokens)\n", EstimateTokens(s))
}
