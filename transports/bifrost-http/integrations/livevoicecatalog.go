package integrations

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
)

const (
	liveVoiceGuideURL   = "https://developers.openai.com/api/docs/guides/live-conversations.md"
	liveVoiceSchemaURL  = "https://developers.openai.com/api/reference/resources/live/methods/create.md"
	liveVoiceSyncPeriod = 24 * time.Hour
	liveVoiceCacheFile  = "live-built-in-voices.json"
)

// liveVoiceCatalog is a read-only snapshot for requests. The background worker
// publishes a new slice only after both official sources have been read successfully.
// 中文：请求只读当前快照。后台任务在两份官方资料均解析成功后，才一次性替换列表。
type liveVoiceCatalog struct {
	voices *livestore.Table[string, []string]
}

func (c *liveVoiceCatalog) list() []string {
	if c.voices != nil {
		if voices, ok := c.voices.Get("built-in"); ok {
			return voices
		}
	}
	return liveBuiltInVoices[:]
}

// parseLiveVoiceGuide reads only the API name column of the Voice options table.
// Do not collect examples, custom IDs, or display names from the rest of the page.
// 中文：仅解析 Voice options 表格的 API name 列，不把示例、音色 ID 或展示名称当作音色。
func parseLiveVoiceGuide(document string) ([]string, error) {
	_, section, ok := strings.Cut(document, "### Voice options")
	if !ok {
		return nil, fmt.Errorf("Live voice options section not found")
	}
	lines := strings.Split(section, "\n")
	column, columns := -1, 0
	var complete bool
	var voices []string
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !strings.HasPrefix(line, "|") {
			if column >= 0 {
				// Require content after the table, rather than accepting a truncated download.
				complete = strings.TrimSpace(strings.Join(lines[i:], "\n")) != ""
				break
			}
			if strings.HasPrefix(line, "#") {
				break
			}
			continue
		}
		if !strings.HasSuffix(line, "|") {
			return nil, fmt.Errorf("incomplete Live voice table row")
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if column < 0 {
			for j, cell := range cells {
				if strings.TrimSpace(cell) == "API name" {
					column, columns = j, len(cells)
					break
				}
			}
			continue
		}
		if len(cells) != columns {
			return nil, fmt.Errorf("incomplete Live voice table row")
		}
		cell := strings.TrimSpace(cells[column])
		if strings.Trim(cell, "-: ") == "" && len(voices) == 0 {
			continue // Markdown table separator / Markdown 表格分隔行
		}
		name := strings.Trim(cell, "`")
		if cell != "`"+name+"`" || !voiceIDValid(name) {
			return nil, fmt.Errorf("invalid Live voice table row")
		}
		voices = append(voices, name)
	}
	if !complete || len(voices) == 0 {
		return nil, fmt.Errorf("Live voice options table missing or incomplete")
	}
	return voices, nil
}

// markdownField returns one generated API reference field and its indented
// children, excluding siblings. The reference describes a tree using Markdown
// list indentation, so we can walk session -> audio -> output -> voice.
// 中文：按 API 参考文档的 Markdown 缩进读取字段子树，只定位会话输出音色字段。
func markdownField(lines []string, prefix string) []string {
	for i, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		depth := len(line) - len(strings.TrimLeft(line, " "))
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			next := strings.TrimLeft(lines[j], " ")
			if strings.HasPrefix(next, "#") || strings.HasPrefix(next, "- `") && len(lines[j])-len(next) <= depth {
				end = j
				break
			}
		}
		return lines[i:end]
	}
	return nil
}

// parseLiveVoiceSchema reads the generated enum suggestions at the exact
// session.audio.output.voice field. Check the enum's declared count so a partial
// document cannot silently remove voices. The free-form string branch is not an enum.
// 中文：读取精确的 voice 字段枚举，并校验文档声明的数量，防止截断页面造成误删。
func parseLiveVoiceSchema(document string) ([]string, error) {
	lines := strings.Split(document, "\n")
	session := markdownField(lines, "- `session:")
	audio := markdownField(session, "  - `audio:")
	output := markdownField(audio, "    - `output:")
	voice := markdownField(output, "      - `voice:")
	enum := markdownField(voice, "        - `\"")
	if len(enum) == 0 {
		return nil, fmt.Errorf("Live voice schema enumeration not found")
	}
	summary := strings.Trim(strings.TrimPrefix(enum[0], "        - "), "`")
	count := 0
	for _, part := range strings.Split(summary, " or ") {
		if number, ok := strings.CutSuffix(part, " more"); ok {
			n, err := strconv.Atoi(number)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("invalid Live voice enumeration count")
			}
			count += n
		} else if name, err := strconv.Unquote(part); err != nil || !voiceIDValid(name) {
			return nil, fmt.Errorf("invalid Live voice enumeration summary")
		} else {
			count++
		}
	}
	var voices []string
	for _, line := range enum[1:] {
		if value, ok := strings.CutPrefix(line, "          - `"); ok {
			name, err := strconv.Unquote(strings.TrimSuffix(value, "`"))
			if err != nil || !voiceIDValid(name) {
				return nil, fmt.Errorf("invalid Live voice enumeration entry")
			}
			voices = append(voices, name)
		}
	}
	if count != len(voices) || len(voices) == 0 {
		return nil, fmt.Errorf("incomplete Live voice enumeration: found %d, expected %d", len(voices), count)
	}
	return voices, nil
}

func fetchLiveVoiceDocument(ctx context.Context, client *http.Client, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/markdown")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	const maxDocumentBytes = 2 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxDocumentBytes {
		return "", fmt.Errorf("document exceeds size limit")
	}
	return string(body), nil
}

// loadCache retains a newer catalog across restarts, even when OpenAI's docs
// are temporarily unreachable. The cache stores public names only.
// 中文：网络暂时不可用时，重启也能复用上次成功的公开名称列表，不含密钥或自定义音色。
func (c *liveVoiceCatalog) loadCache(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var voices []string
	if err := sonic.Unmarshal(data, &voices); err != nil {
		return err
	}
	if len(voices) == 0 {
		return fmt.Errorf("empty Live voice cache")
	}
	for _, name := range voices {
		if !voiceIDValid(name) {
			return fmt.Errorf("invalid Live voice cache entry")
		}
	}
	slices.Sort(voices)
	voices = slices.Compact(voices)
	if c.voices != nil {
		c.voices.Put("built-in", voices)
	}
	return nil
}

// saveLiveVoiceCache replaces the cache atomically; an interrupted write
// must not destroy the last successful snapshot. 中文：原子替换缓存，避免写入中断损坏旧版本。
func saveLiveVoiceCache(path string, voices []string) error {
	data, err := sonic.Marshal(voices)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".live-voices-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func (c *liveVoiceCatalog) refresh(ctx context.Context, client *http.Client, logger schemas.Logger, cachePath string) error {
	guide, err := fetchLiveVoiceDocument(ctx, client, liveVoiceGuideURL)
	if err != nil {
		return fmt.Errorf("Live voice guide: %w", err)
	}
	guideVoices, err := parseLiveVoiceGuide(guide)
	if err != nil {
		return err
	}
	schema, err := fetchLiveVoiceDocument(ctx, client, liveVoiceSchemaURL)
	if err != nil {
		return fmt.Errorf("Live voice schema: %w", err)
	}
	schemaVoices, err := parseLiveVoiceSchema(schema)
	if err != nil {
		return err
	}
	// Replace with the union, not an append to the old snapshot: a voice
	// removed from both sources disappears from discovery, but is not blocked
	// at inference. 中文：取两份资料的新并集，支持新增和删除，不改变推理校验。
	voices := append(guideVoices, schemaVoices...)
	slices.Sort(voices)
	voices = slices.Compact(voices)
	old := c.list()
	var added, removed []string
	for _, name := range voices {
		if !slices.Contains(old, name) {
			added = append(added, name)
		}
	}
	for _, name := range old {
		if !slices.Contains(voices, name) {
			removed = append(removed, name)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.voices != nil {
		c.voices.Put("built-in", voices)
	}
	if err := saveLiveVoiceCache(cachePath, voices); err != nil {
		logger.Warn("Live voice catalog cache update failed: %v", err)
	}
	logger.Info("Live voice catalog synced: %d voices, added=%v, removed=%v", len(voices), added, removed)
	return nil
}

// run refreshes immediately and then every 24 hours. The server's context
// cancels requests and stops the ticker on shutdown. 中文：启动即同步，之后每天更新，退出时停止。
func (c *liveVoiceCatalog) run(ctx context.Context, client *http.Client, logger schemas.Logger, cachePath string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := c.refresh(ctx, client, logger, cachePath); err != nil && ctx.Err() == nil {
			logger.Warn("Live voice catalog sync failed; keeping previous voices: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
