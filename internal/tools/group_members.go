package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/memory"
)

// MatchedMember 表示按称呼/昵称/外号/QQ号检索到的群成员候选及匹配置信度。
type MatchedMember struct {
	Member    gateway.GroupMember
	Score     int
	MatchedBy string
}

func isAtAllQuery(q string) bool {
	low := strings.ToLower(strings.TrimSpace(q))
	low = strings.TrimPrefix(low, "@")
	low = strings.TrimSpace(low)
	switch low {
	case "all", "everyone", "全体", "全体成员", "所有人", "全员", "大家":
		return true
	}
	return strings.Contains(low, "全体成员") || strings.Contains(low, "@all")
}

func normalizeMemberText(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsSpace(r) {
			continue
		}
		if unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func memberDisplayName(m gateway.GroupMember) string {
	if strings.TrimSpace(m.Card) != "" {
		return strings.TrimSpace(m.Card)
	}
	if strings.TrimSpace(m.Nickname) != "" {
		return strings.TrimSpace(m.Nickname)
	}
	return strconv.FormatInt(m.UserID, 10)
}

func memberRoleBadge(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner":
		return "[群主]"
	case "admin":
		return "[管理]"
	default:
		return ""
	}
}

func scoreNameMatch(query, candidate string) int {
	q := strings.ToLower(strings.TrimSpace(query))
	c := strings.ToLower(strings.TrimSpace(candidate))
	if q == "" || c == "" {
		return 0
	}
	if q == c {
		return 100
	}
	nq := normalizeMemberText(q)
	nc := normalizeMemberText(c)
	if nq != "" && nq == nc {
		return 95
	}
	if strings.HasPrefix(c, q) || (nq != "" && strings.HasPrefix(nc, nq)) {
		return 85
	}
	if strings.Contains(c, q) || (nq != "" && strings.Contains(nc, nq)) {
		return 78
	}
	if len([]rune(nc)) >= 2 && strings.Contains(nq, nc) {
		return 65
	}
	return 0
}

// MatchGroupMembers 在给定群成员列表与长期画像别名中按 query 检索匹配成员。
func MatchGroupMembers(
	members []gateway.GroupMember,
	profiles []memory.UserProfile,
	query string,
	masterQQ int64,
	masterName string,
	selfQQ int64,
) []MatchedMember {
	q := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	if q == "" {
		return nil
	}

	byUID := make(map[int64]gateway.GroupMember, len(members))
	for _, m := range members {
		if m.UserID > 0 {
			byUID[m.UserID] = m
		}
	}

	// 1) 纯数字 QQ 号直达
	if uid, err := strconv.ParseInt(q, 10, 64); err == nil && uid > 0 {
		if m, ok := byUID[uid]; ok {
			return []MatchedMember{{Member: m, Score: 100, MatchedBy: "QQ号"}}
		}
		return nil
	}

	// 2) 主人代称直达（"主人" / "哥哥" / MasterName）
	lowQ := strings.ToLower(q)
	if masterQQ > 0 && (lowQ == "主人" || lowQ == "哥哥" || (masterName != "" && scoreNameMatch(q, masterName) >= 90)) {
		if m, ok := byUID[masterQQ]; ok {
			return []MatchedMember{{Member: m, Score: 100, MatchedBy: "主人身份"}}
		}
	}

	// 3) 汇总每个成员来自 SQLite user_profiles 的已知名字与外号
	aliasMap := map[int64][]string{}
	for _, p := range profiles {
		uid, err := strconv.ParseInt(strings.TrimSpace(p.UserID), 10, 64)
		if err != nil || uid <= 0 {
			continue
		}
		if _, inGroup := byUID[uid]; !inGroup {
			continue
		}
		if s := strings.TrimSpace(p.PrimaryName); s != "" {
			aliasMap[uid] = append(aliasMap[uid], s)
		}
		for _, a := range p.Aliases {
			if s := strings.TrimSpace(a); s != "" {
				aliasMap[uid] = append(aliasMap[uid], s)
			}
		}
	}

	var matched []MatchedMember
	for _, m := range members {
		if m.UserID <= 0 || (selfQQ > 0 && m.UserID == selfQQ) {
			continue
		}
		bestScore := 0
		bestBy := ""
		if sc := scoreNameMatch(q, m.Card); sc > bestScore {
			bestScore = sc
			bestBy = "群名片"
		}
		if sc := scoreNameMatch(q, m.Nickname); sc > bestScore {
			bestScore = sc
			bestBy = "QQ昵称"
		}
		for _, alias := range aliasMap[m.UserID] {
			if sc := scoreNameMatch(q, alias); sc > 0 {
				// 档案外号略让位于精确群名片，但足够高以稳定命中
				adj := sc - 2
				if adj > bestScore {
					bestScore = adj
					bestBy = "画像外号:" + alias
				}
			}
		}
		if bestScore > 0 {
			matched = append(matched, MatchedMember{
				Member:    m,
				Score:     bestScore,
				MatchedBy: bestBy,
			})
		}
	}

	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].Score != matched[j].Score {
			return matched[i].Score > matched[j].Score
		}
		return matched[i].Member.UserID < matched[j].Member.UserID
	})
	return matched
}

func fetchProfilesForGroup(mem *memory.Store, groupID int64) []memory.UserProfile {
	if mem == nil {
		return nil
	}
	scope := "group:" + strconv.FormatInt(groupID, 10)
	var out []memory.UserProfile
	if ps, err := mem.ListProfiles(scope, 200); err == nil {
		out = append(out, ps...)
	}
	// 跨群画像补充外号（后续会严格与当前群成员列表求交集，绝不越群乱匹配）
	if all, err := mem.ListProfiles("", 300); err == nil {
		out = append(out, all...)
	}
	return out
}

// resolveMemberInGroup 查询群成员并按称呼解析候选；缓存未命中时自动刷新一次最新成员列表。
func resolveMemberInGroup(ctx context.Context, deps ActionDeps, groupID int64, query string) ([]MatchedMember, error) {
	if deps.Gateway == nil {
		return nil, fmt.Errorf("onebot gateway not ready")
	}
	var masterQQ, selfQQ int64
	var masterName string
	if deps.Config != nil {
		masterQQ = deps.Config.Target.QQ
		masterName = deps.Config.MasterName
		selfQQ = deps.Config.Connection.QQ
	}
	profiles := fetchProfilesForGroup(deps.Memory, groupID)

	members, err := deps.Gateway.GetGroupMemberList(ctx, groupID, false)
	if err != nil {
		return nil, err
	}
	res := MatchGroupMembers(members, profiles, query, masterQQ, masterName, selfQQ)
	if len(res) == 0 {
		if fresh, ferr := deps.Gateway.GetGroupMemberList(ctx, groupID, true); ferr == nil {
			res = MatchGroupMembers(fresh, profiles, query, masterQQ, masterName, selfQQ)
		}
	}
	return res, nil
}

func splitAtTargets(raw string) []string {
	replacer := strings.NewReplacer("，", ",", "、", ",", ";", ",", "；", ",", "\n", ",")
	parts := strings.Split(replacer.Replace(raw), ",")
	var out []string
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func registerGroupMemberTools(reg *Registry, deps ActionDeps) {
	// list_group_members：查看当前群成员名单或按昵称/名片/外号搜索群友 QQ 号
	reg.Register(Spec{
		Name:        "list_group_members",
		Description: "查看当前 QQ 群的成员名单（含群主/管理员、群名片、QQ 昵称和 QQ 号），也可按称呼/外号/QQ 号搜索对应群友。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":   map[string]any{"type": "string", "description": "可选：要搜索的群友昵称、群名片、外号或 QQ 号；留空则返回当前群成员名单"},
				"limit":   map[string]any{"type": "integer", "description": "可选：最多返回人数（默认 50，最大 150）"},
				"offset":  map[string]any{"type": "integer", "description": "可选：分页起始偏移（默认 0）"},
				"refresh": map[string]any{"type": "boolean", "description": "可选：是否跳过缓存强制刷新最新群成员列表"},
			},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if tc.Mode != "group" {
				return ToolResult{Success: false, Error: "not_group", Content: "查看群成员名单只能在群聊里使用哦"}
			}
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: true, Content: "（沙盒模式无真实 QQ 群成员列表）"}
			}
			gid, err := strconv.ParseInt(tc.ChatID, 10, 64)
			if err != nil || gid <= 0 {
				return ToolResult{Success: false, Error: "invalid_group_id", Content: "无效的群号"}
			}
			var args struct {
				Query   string `json:"query"`
				Limit   int    `json:"limit"`
				Offset  int    `json:"offset"`
				Refresh bool   `json:"refresh"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			limit := args.Limit
			if limit <= 0 {
				limit = 50
			}
			if limit > 150 {
				limit = 150
			}
			offset := args.Offset
			if offset < 0 {
				offset = 0
			}

			members, err := deps.Gateway.GetGroupMemberList(ctx, gid, args.Refresh)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "拉取群成员列表失败：" + err.Error()}
			}
			if len(members) == 0 {
				return ToolResult{Success: true, Content: "当前群成员列表为空。"}
			}

			q := strings.TrimSpace(args.Query)
			if q != "" {
				var masterQQ, selfQQ int64
				var masterName string
				if deps.Config != nil {
					masterQQ = deps.Config.Target.QQ
					masterName = deps.Config.MasterName
					selfQQ = deps.Config.Connection.QQ
				}
				profiles := fetchProfilesForGroup(deps.Memory, gid)
				matched := MatchGroupMembers(members, profiles, q, masterQQ, masterName, selfQQ)
				if len(matched) == 0 && !args.Refresh {
					if fresh, ferr := deps.Gateway.GetGroupMemberList(ctx, gid, true); ferr == nil {
						members = fresh
						matched = MatchGroupMembers(members, profiles, q, masterQQ, masterName, selfQQ)
					}
				}
				if len(matched) == 0 {
					return ToolResult{
						Success: true,
						Content: fmt.Sprintf("在当前群（共 %d 人）里没找到叫「%s」的群友，可以不带 query 查看完整名单确认昵称。", len(members), q),
					}
				}
				if len(matched) > 15 {
					matched = matched[:15]
				}
				var sb strings.Builder
				sb.WriteString(fmt.Sprintf("在群 %d（共 %d 人）中找到 %d 位匹配「%s」的成员：\n", gid, len(members), len(matched), q))
				for i, m := range matched {
					badge := memberRoleBadge(m.Member.Role)
					name := memberDisplayName(m.Member)
					nickPart := ""
					if m.Member.Card != "" && m.Member.Nickname != "" && m.Member.Card != m.Member.Nickname {
						nickPart = " / 昵称:" + m.Member.Nickname
					}
					sb.WriteString(fmt.Sprintf("%d. %s%s%s (QQ:%d, 命中:%s)\n", i+1, badge, name, nickPart, m.Member.UserID, m.MatchedBy))
				}
				return ToolResult{Success: true, Content: strings.TrimSpace(sb.String())}
			}

			// 全名单展示：群主 -> 管理员 -> 普通成员，按 QQ 号稳定排序
			sorted := make([]gateway.GroupMember, len(members))
			copy(sorted, members)
			roleRank := func(r string) int {
				switch strings.ToLower(strings.TrimSpace(r)) {
				case "owner":
					return 0
				case "admin":
					return 1
				default:
					return 2
				}
			}
			sort.SliceStable(sorted, func(i, j int) bool {
				ri, rj := roleRank(sorted[i].Role), roleRank(sorted[j].Role)
				if ri != rj {
					return ri < rj
				}
				return sorted[i].UserID < sorted[j].UserID
			})

			total := len(sorted)
			if offset >= total {
				return ToolResult{Success: true, Content: fmt.Sprintf("群 %d 共 %d 人，offset=%d 已超出名单范围。", gid, total, offset)}
			}
			end := offset + limit
			if end > total {
				end = total
			}
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("群 %d 成员名单（共 %d 人，当前显示第 %d-%d 位）：\n", gid, total, offset+1, end))
			for idx, m := range sorted[offset:end] {
				badge := memberRoleBadge(m.Role)
				name := memberDisplayName(m)
				nickPart := ""
				if m.Card != "" && m.Nickname != "" && m.Card != m.Nickname {
					nickPart = " / 昵称:" + m.Nickname
				}
				sb.WriteString(fmt.Sprintf("%d. %s%s%s (QQ:%d)\n", offset+idx+1, badge, name, nickPart, m.UserID))
			}
			if end < total {
				sb.WriteString(fmt.Sprintf("……还有 %d 人未列出，可传 offset=%d 翻页或传 query 搜索特定群友。", total-end, end))
			}
			return ToolResult{Success: true, Content: strings.TrimSpace(sb.String())}
		},
	})

	// at_group_member：按昵称/群名片/外号/QQ 号查人并真正发送群聊 @ 艾特
	reg.Register(Spec{
		Name:        "at_group_member",
		Description: "在当前群聊中根据群友的昵称、群名片、外号或 QQ 号查找对方并真正发出 @ 提醒（支持用逗号同时艾特最多 3 位，禁止艾特全体成员）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"target":  map[string]any{"type": "string", "description": "要艾特的群友昵称、群名片、外号或 QQ 号（多人用逗号分隔，最多 3 人）"},
				"message": map[string]any{"type": "string", "description": "可选：艾特对方时顺带发出的那句话（留空则只发 @）"},
			},
			"required": []string{"target"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if tc.Mode != "group" {
				return ToolResult{Success: false, Error: "not_group", Content: "艾特群友只能在群聊里使用哦"}
			}
			var args struct {
				Target  string `json:"target"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			targets := splitAtTargets(args.Target)
			if len(targets) == 0 {
				return ToolResult{Success: false, Error: "empty_target", Content: "请告诉我你想艾特哪位群友"}
			}
			if len(targets) > 3 {
				return ToolResult{Success: false, Error: "too_many_targets", Content: "一次最多同时艾特 3 位群友，别刷屏哦"}
			}
			for _, t := range targets {
				if isAtAllQuery(t) {
					return ToolResult{Success: false, Error: "forbidden_at_all", Content: "不能艾特全体成员哦，请指定具体群友"}
				}
			}
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: true, Content: fmt.Sprintf("（沙盒模式模拟 @%s %s）", strings.Join(targets, " @"), strings.TrimSpace(args.Message))}
			}
			if deps.Gateway.AllowSend != nil && !deps.Gateway.AllowSend(tc.ChatID, tc.Mode) {
				return ToolResult{Success: false, Error: "firewall", Content: "出站防火墙拦截了本次群艾特"}
			}
			gid, err := strconv.ParseInt(tc.ChatID, 10, 64)
			if err != nil || gid <= 0 {
				return ToolResult{Success: false, Error: "invalid_group_id", Content: "无效的群号"}
			}

			var targetQQs []int64
			var resolvedNames []string
			var notFound []string
			var ambiguous []string

			for _, t := range targets {
				matched, err := resolveMemberInGroup(ctx, deps, gid, t)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "查询群成员失败：" + err.Error()}
				}
				if len(matched) == 0 {
					notFound = append(notFound, t)
					continue
				}
				// 如果存在多个同分候选（如两人都叫类似名字），不瞎猜，返回候选用 QQ 号精确确认
				if len(matched) > 1 && matched[0].Score < 95 && matched[0].Score == matched[1].Score {
					var cands []string
					for i := 0; i < len(matched) && i < 4; i++ {
						if matched[i].Score < matched[0].Score {
							break
						}
						cands = append(cands, fmt.Sprintf("%s(QQ:%d)", memberDisplayName(matched[i].Member), matched[i].Member.UserID))
					}
					ambiguous = append(ambiguous, fmt.Sprintf("「%s」匹配到多位：%s", t, strings.Join(cands, "、")))
					continue
				}
				pick := matched[0].Member
				targetQQs = append(targetQQs, pick.UserID)
				resolvedNames = append(resolvedNames, fmt.Sprintf("%s(%d)", memberDisplayName(pick), pick.UserID))
			}

			if len(ambiguous) > 0 && len(targetQQs) == 0 {
				return ToolResult{
					Success: false,
					Error:   "ambiguous_target",
					Content: strings.Join(ambiguous, "；") + "。请确认具体 QQ 号后再次调用 at_group_member。",
				}
			}
			if len(targetQQs) == 0 {
				return ToolResult{
					Success: false,
					Error:   "member_not_found",
					Content: fmt.Sprintf("在当前群里没找到「%s」，可以先调用 list_group_members 查看群成员名单确认昵称或 QQ 号。", strings.Join(notFound, "、")),
				}
			}

			if err := deps.Gateway.SendGroupAt(ctx, gid, targetQQs, args.Message); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "发送 @ 提醒失败：" + err.Error()}
			}

			var notes []string
			notes = append(notes, fmt.Sprintf("已真正发出群聊 @ 提醒：%s", strings.Join(resolvedNames, "、")))
			if strings.TrimSpace(args.Message) != "" {
				notes = append(notes, "附带消息也已一并发送，无需重复发同一句话（如无额外补充可直接输出 [SKIP]）")
			}
			if len(notFound) > 0 {
				notes = append(notes, "未找到："+strings.Join(notFound, "、"))
			}
			if len(ambiguous) > 0 {
				notes = append(notes, strings.Join(ambiguous, "；"))
			}
			return ToolResult{Success: true, Content: strings.Join(notes, "。")}
		},
	})
}
