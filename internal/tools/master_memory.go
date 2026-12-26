package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"AstrumYouye/internal/memory"
)

var xmlMsgExtractRe = regexp.MustCompile(`(?s)<message\s+[^>]*speaker="([^"]*)"[^>]*>(.*?)</message>`)

func formatCleanHistoryLine(role, content, ts string) string {
	txt := strings.TrimSpace(content)
	if txt == "" {
		return ""
	}
	timePart := ""
	if strings.TrimSpace(ts) != "" {
		timePart = "[" + strings.TrimSpace(ts) + "] "
	}
	if role == "assistant" {
		if r := []rune(txt); len(r) > 220 {
			txt = string(r[:220]) + "…"
		}
		return fmt.Sprintf("%s幽夜：%s", timePart, strings.ReplaceAll(txt, "\n", " "))
	}
	if role == "tool" {
		return ""
	}
	matches := xmlMsgExtractRe.FindAllStringSubmatch(txt, -1)
	if len(matches) > 0 {
		var lines []string
		for _, m := range matches {
			speaker := strings.TrimSpace(m[1])
			body := strings.TrimSpace(strings.ReplaceAll(m[2], "\n", " "))
			if body == "" {
				continue
			}
			if r := []rune(body); len(r) > 180 {
				body = string(r[:180]) + "…"
			}
			lines = append(lines, fmt.Sprintf("%s%s：%s", timePart, speaker, body))
		}
		return strings.Join(lines, "\n")
	}
	if r := []rune(txt); len(r) > 200 {
		txt = string(r[:200]) + "…"
	}
	return fmt.Sprintf("%s%s：%s", timePart, role, strings.ReplaceAll(txt, "\n", " "))
}

func isAuthorizedMasterPrivate(tc ToolContext, deps ActionDeps) bool {
	if tc.Mode != "master_private" || !tc.IsMaster {
		return false
	}
	masterQQ := deps.Config.GetMasterQQ()
	if deps.Config == nil || masterQQ <= 0 {
		return false
	}
	return tc.UserID == masterQQ
}

func registerMasterMemoryTool(reg *Registry, deps ActionDeps) {
	reg.Register(Spec{
		Name:              "inspect_group_memory",
		MasterPrivateOnly: true,
		Description:       "【仅限主人私聊专属权限】帮主人查看其他 QQ 群的记忆：可列出已记录群聊、查阅指定群或全部群的长期日记回忆（支持关键词语义检索）、最近群聊记录或群友画像。群聊和非主人私聊严格禁止调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"list_groups", "diaries", "history", "profiles"},
					"description": "操作类型：list_groups(列出各群概览)、diaries(查长期日记回忆)、history(查某群最近原始聊天记录)、profiles(查群友档案)",
				},
				"group_id": map[string]any{
					"type":        "string",
					"description": "目标群号（如 1057020972）；查 diaries/profiles 时可填 all 或留空查看全部群；查 history 时请填具体群号",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "可选：关键词或语义搜索问题（用于 diaries 语义检索或 history/profiles 过滤）",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "可选：返回条数（diaries 默认 10 上限 30；history 默认 25 上限 60；profiles 默认 15 上限 40）",
				},
			},
			"required": []string{"action"},
		},
		Handler: func(_ context.Context, tc ToolContext, rawArgs string) ToolResult {
			// 四重物理鉴权：仅允许主人本人在 master_private 私聊会话内调用
			if !isAuthorizedMasterPrivate(tc, deps) {
				return ToolResult{
					Success: false,
					Error:   "forbidden_master_private_only",
					Content: "跨群记忆查看权限仅限主人在私聊里使用，已拦截本次越权访问。",
				}
			}
			if deps.Memory == nil {
				return ToolResult{Success: false, Error: "no_memory", Content: "记忆库未就绪"}
			}
			var args struct {
				Action  string `json:"action"`
				GroupID string `json:"group_id"`
				Query   string `json:"query"`
				Limit   int    `json:"limit"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			action := strings.ToLower(strings.TrimSpace(args.Action))
			gid := strings.TrimSpace(args.GroupID)
			gid = strings.TrimPrefix(gid, "group:")
			q := strings.TrimSpace(args.Query)

			switch action {
			case "list_groups":
				allChats := deps.Memory.ListAllChats(1)
				groupSet := map[string]bool{}
				tCfg := deps.Config.GetTargetConfig()
				if deps.Config != nil {
					for _, g := range tCfg.Groups {
						groupSet[strconv.FormatInt(g, 10)] = true
					}
				}
				for cid := range allChats {
					if _, err := strconv.ParseInt(cid, 10, 64); err == nil && cid != strconv.FormatInt(tCfg.QQ, 10) {
						groupSet[cid] = true
					}
				}
				var gids []string
				for g := range groupSet {
					gids = append(gids, g)
				}
				sort.Strings(gids)
				if len(gids) == 0 {
					return ToolResult{Success: true, Content: "目前记忆库里还没有其他群聊记录。"}
				}
				var sb strings.Builder
				sb.WriteString("主人，目前可查阅的群聊列表：\n")
				for _, g := range gids {
					diaries, _ := deps.Memory.ListDiaries("group:"+g, "", 200)
					hist, _ := deps.Memory.GetHistory(g, 200)
					lastTime := "-"
					if len(hist) > 0 && hist[len(hist)-1].Time != "" {
						lastTime = hist[len(hist)-1].Time
					}
					sb.WriteString(fmt.Sprintf("- 群 %s | 日记 %d 条 | 近期对话 %d 条 | 最近活跃 %s\n", g, len(diaries), len(hist), lastTime))
				}
				return ToolResult{Success: true, Content: strings.TrimSpace(sb.String())}

			case "diaries":
				limit := args.Limit
				if limit <= 0 {
					limit = 10
				}
				if limit > 30 {
					limit = 30
				}
				var recs []memory.DiaryRecord
				if q != "" {
					if gid == "" || strings.EqualFold(gid, "all") {
						recs, _ = deps.Memory.SearchDiaries(nil, q, limit, true)
					} else {
						recs, _ = deps.Memory.SearchDiaries([]string{"group:" + gid}, q, limit, false)
					}
				} else {
					scope := ""
					if gid != "" && !strings.EqualFold(gid, "all") {
						scope = "group:" + gid
					}
					recs, _ = deps.Memory.ListDiaries(scope, "", limit)
				}
				if len(recs) == 0 {
					return ToolResult{Success: true, Content: fmt.Sprintf("没有找到匹配的群聊日记（group=%s query=%q）。", gid, q)}
				}
				var sb strings.Builder
				sb.WriteString(fmt.Sprintf("为主人查到 %d 条群聊日记回忆：\n", len(recs)))
				for i, d := range recs {
					sc := d.Scope
					if sc == "" {
						sc = "global"
					}
					sb.WriteString(fmt.Sprintf("%d. [%s][%s] %s\n", i+1, sc, d.SummaryTime, strings.TrimSpace(d.Content)))
				}
				return ToolResult{Success: true, Content: strings.TrimSpace(sb.String())}

			case "history":
				if gid == "" || strings.EqualFold(gid, "all") {
					return ToolResult{Success: false, Error: "missing_group_id", Content: "查原始聊天记录需要指定具体群号哦，可以先用 action=list_groups 看群列表。"}
				}
				limit := args.Limit
				if limit <= 0 {
					limit = 25
				}
				if limit > 60 {
					limit = 60
				}
				fetchN := limit
				if q != "" && fetchN < 120 {
					fetchN = 120
				}
				entries, err := deps.Memory.GetHistory(gid, fetchN)
				if err != nil || len(entries) == 0 {
					return ToolResult{Success: true, Content: fmt.Sprintf("群 %s 暂时没有可查看的聊天记录。", gid)}
				}
				qLow := strings.ToLower(q)
				var lines []string
				for _, e := range entries {
					line := formatCleanHistoryLine(e.Role, e.Content, e.Time)
					if line == "" {
						continue
					}
					if qLow != "" && !strings.Contains(strings.ToLower(line), qLow) {
						continue
					}
					lines = append(lines, line)
				}
				if len(lines) > limit {
					lines = lines[len(lines)-limit:]
				}
				if len(lines) == 0 {
					return ToolResult{Success: true, Content: fmt.Sprintf("群 %s 最近记录里没找到包含「%s」的内容。", gid, q)}
				}
				return ToolResult{
					Success: true,
					Content: fmt.Sprintf("群 %s 最近 %d 条聊天记录：\n%s", gid, len(lines), strings.Join(lines, "\n")),
				}

			case "profiles":
				limit := args.Limit
				if limit <= 0 {
					limit = 15
				}
				if limit > 40 {
					limit = 40
				}
				scope := ""
				if gid != "" && !strings.EqualFold(gid, "all") {
					scope = "group:" + gid
				}
				ps, err := deps.Memory.ListProfiles(scope, 200)
				if err != nil || len(ps) == 0 {
					return ToolResult{Success: true, Content: "暂未找到相关群友画像档案。"}
				}
				qLow := strings.ToLower(q)
				var lines []string
				for _, p := range ps {
					summary := fmt.Sprintf("- [%s] %s(QQ:%s) 别名:%s 喜好:%s 特点:%s 事实:%s",
						p.Scope, p.PrimaryName, p.UserID,
						strings.Join(p.Aliases, "/"),
						strings.Join(p.Preferences, "、"),
						strings.Join(p.Traits, "、"),
						strings.Join(p.Facts, "；"),
					)
					if qLow != "" && !strings.Contains(strings.ToLower(summary), qLow) {
						continue
					}
					lines = append(lines, summary)
					if len(lines) >= limit {
						break
					}
				}
				if len(lines) == 0 {
					return ToolResult{Success: true, Content: fmt.Sprintf("没有找到匹配「%s」的群友档案。", q)}
				}
				return ToolResult{
					Success: true,
					Content: fmt.Sprintf("为主人查到 %d 份群友档案：\n%s", len(lines), strings.Join(lines, "\n")),
				}

			default:
				return ToolResult{Success: false, Error: "invalid_action", Content: "action 仅支持 list_groups / diaries / history / profiles"}
			}
		},
	})
}
