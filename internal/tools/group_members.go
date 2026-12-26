package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/llm"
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
		masterQQ = deps.Config.GetMasterQQ()
		masterName = deps.Config.GetMasterName()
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
					masterQQ = deps.Config.GetMasterQQ()
					masterName = deps.Config.GetMasterName()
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

	// inspect_qq_profile：查看群友/好友/说话人/主人的高清 QQ 头像（自动视觉识图+生成[img:XXX]索引）与最新个性签名、资料卡
	reg.Register(Spec{
		Name:        "inspect_qq_profile",
		Description: "查看指定群友、好友或当前说话人的 QQ 高清头像（自动识图看懂头像画面并保存 [img:XXX] 索引）、最新个性签名与资料卡（昵称、群名片、头衔、QQ等级等）。留空 target 或传\"我\"表示查看当前发消息的人。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"target":         map[string]any{"type": "string", "description": "可选：要查看的对象（QQ号、群名片、QQ昵称、好友备注、外号，或填\"我\"/\"主人\"/\"幽夜\"）；留空默认查看当前说话人"},
				"analyze_avatar": map[string]any{"type": "boolean", "description": "是否自动拉取高清 QQ 头像并用视觉模型看懂头像画面，默认 true"},
				"send_avatar":    map[string]any{"type": "boolean", "description": "是否把对方高清头像原图直接发到当前聊天，默认 false（仅对方明确要发原图时传 true）"},
			},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			return runInspectQQProfile(ctx, deps, tc, rawArgs)
		},
	})
}

func resolveProfileTargetUID(ctx context.Context, deps ActionDeps, tc ToolContext, rawTarget string) (uid int64, groupID int64, ambigMsg string, err error) {
	if tc.Mode == "group" {
		groupID, _ = strconv.ParseInt(tc.ChatID, 10, 64)
	}
	q := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rawTarget), "@"))
	low := strings.ToLower(q)

	var masterQQ, selfQQ int64
	var robotName string
	if deps.Config != nil {
		masterQQ = deps.Config.GetMasterQQ()
		selfQQ = deps.Config.Connection.QQ
		robotName = strings.TrimSpace(deps.Config.GetRobotName())
	}

	// 1. 留空或指代当前说话人
	if q == "" || low == "我" || low == "我的" || low == "说话人" || low == "me" || low == "self" {
		if tc.UserID > 0 {
			return tc.UserID, groupID, "", nil
		}
		if tc.IsMaster && masterQQ > 0 {
			return masterQQ, groupID, "", nil
		}
		return 0, groupID, "", fmt.Errorf("未提供目标对象且当前会话缺少发言人 QQ 号")
	}
	// 2. 指代主人
	if low == "主人" || low == "master" {
		if masterQQ > 0 {
			return masterQQ, groupID, "", nil
		}
	}
	// 3. 指代机器人自己
	if low == "你" || low == "你自己" || low == "自己" || (robotName != "" && strings.EqualFold(q, robotName)) {
		if selfQQ > 0 {
			return selfQQ, groupID, "", nil
		}
	}
	// 4. 纯数字 QQ 号直达
	if parsed, pErr := strconv.ParseInt(q, 10, 64); pErr == nil && parsed > 0 {
		return parsed, groupID, "", nil
	}
	// 5. 群聊下优先按群成员列表与群友画像别名匹配
	if groupID > 0 && deps.Gateway != nil {
		matched, mErr := resolveMemberInGroup(ctx, deps, groupID, q)
		if mErr == nil && len(matched) > 0 {
			if len(matched) > 1 && matched[0].Score < 95 && matched[0].Score == matched[1].Score {
				var cands []string
				for i := 0; i < len(matched) && i < 4; i++ {
					cands = append(cands, fmt.Sprintf("%s(%d)", memberDisplayName(matched[i].Member), matched[i].Member.UserID))
				}
				return 0, groupID, fmt.Sprintf("「%s」在群里匹配到多位成员：%s，请补充更精确的昵称或 QQ 号。", q, strings.Join(cands, "、")), nil
			}
			return matched[0].Member.UserID, groupID, "", nil
		}
	}
	// 6. 好友列表按备注/昵称模糊匹配（兼容私聊或查不在本群的好友）
	if deps.Gateway != nil {
		if friends, fErr := deps.Gateway.GetFriendList(ctx); fErr == nil && len(friends) > 0 {
			bestScore := 0
			var bestUID int64
			for _, fr := range friends {
				if fr.UserID <= 0 {
					continue
				}
				sc := scoreNameMatch(q, fr.Remark)
				if s2 := scoreNameMatch(q, fr.Nickname); s2 > sc {
					sc = s2
				}
				if sc > bestScore {
					bestScore = sc
					bestUID = fr.UserID
				}
			}
			if bestScore >= 65 && bestUID > 0 {
				return bestUID, groupID, "", nil
			}
		}
	}
	// 7. SQLite 长期档案跨群别名兜底
	if deps.Memory != nil {
		if allProfs, pErr := deps.Memory.ListProfiles("", 300); pErr == nil {
			bestScore := 0
			var bestUID int64
			for _, pr := range allProfs {
				pid, pErr := strconv.ParseInt(strings.TrimSpace(pr.UserID), 10, 64)
				if pErr != nil || pid <= 0 {
					continue
				}
				sc := scoreNameMatch(q, pr.PrimaryName)
				for _, al := range pr.Aliases {
					if s2 := scoreNameMatch(q, al); s2 > sc {
						sc = s2
					}
				}
				if sc > bestScore {
					bestScore = sc
					bestUID = pid
				}
			}
			if bestScore >= 78 && bestUID > 0 {
				return bestUID, groupID, "", nil
			}
		}
	}
	return 0, groupID, "", fmt.Errorf("未找到名为「%s」的群友或好友（可直接提供对方的 QQ 号）", q)
}

func formatQQProfileSummary(p gateway.QQUserProfile) []string {
	var lines []string
	lines = append(lines, fmt.Sprintf("【QQ 资料卡】QQ：%d", p.UserID))
	if p.Nickname != "" {
		lines = append(lines, "QQ 昵称："+p.Nickname)
	}
	if p.Card != "" && p.Card != p.Nickname {
		lines = append(lines, "群名片："+p.Card)
	}
	if p.Remark != "" && p.Remark != p.Nickname && p.Remark != p.Card {
		lines = append(lines, "好友备注："+p.Remark)
	}
	if p.Sign != "" {
		lines = append(lines, "个性签名："+p.Sign)
	} else {
		lines = append(lines, "个性签名：（未设置或对方隐私未公开）")
	}
	var meta []string
	switch strings.ToLower(p.Sex) {
	case "male":
		meta = append(meta, "性别：男")
	case "female":
		meta = append(meta, "性别：女")
	}
	if p.Age > 0 {
		meta = append(meta, fmt.Sprintf("年龄：%d", p.Age))
	}
	if p.Level > 0 {
		meta = append(meta, fmt.Sprintf("QQ 等级：%d", p.Level))
	}
	if p.QID != "" {
		meta = append(meta, "QID："+p.QID)
	}
	if badge := memberRoleBadge(p.Role); badge != "" {
		meta = append(meta, "群身份："+strings.Trim(badge, "[]"))
	}
	if p.Title != "" {
		meta = append(meta, "群头衔："+p.Title)
	}
	if p.GroupLevel != "" {
		meta = append(meta, "群活跃等级："+p.GroupLevel)
	}
	if p.JoinTime > 0 {
		meta = append(meta, "入群日期："+time.Unix(p.JoinTime, 0).Format("2006-01-02"))
	}
	if len(meta) > 0 {
		lines = append(lines, "资料详情："+strings.Join(meta, " | "))
	}
	return lines
}

func summarizeAvatarWithLLM(ctx context.Context, client *llm.Client, displayName string, imgData []byte, mime string) (string, error) {
	sData, sMime := shrinkImageForToolVision(imgData, mime)
	prompt := fmt.Sprintf(
		"请客观、生动且简明地描述「%s」的这张 QQ 头像（120 字以内）：说明画面主体（如二次元角色/真人/萌宠/风景/物品）、画风、发色瞳色与服饰表情、动作细节、画面上是否有文字，以及整体配色和氛围。不要编造画面里没有的内容。",
		displayName,
	)
	content := []map[string]any{
		{"type": "text", "text": prompt},
		{
			"type": "image_url",
			"image_url": map[string]any{
				"url": fmt.Sprintf("data:%s;base64,%s", sMime, base64.StdEncoding.EncodeToString(sData)),
			},
		},
	}
	subCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	temp := 0.2
	res, err := client.Chat(subCtx, []llm.ChatMessage{{Role: "user", Content: content}}, llm.ChatOptions{
		Temperature: &temp,
		MaxTokens:   300,
		Stream:      false,
		IdleTimeout: 40 * time.Second,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Content), nil
}

func runInspectQQProfile(ctx context.Context, deps ActionDeps, tc ToolContext, rawArgs string) ToolResult {
	var args struct {
		Target        string `json:"target"`
		AnalyzeAvatar *bool  `json:"analyze_avatar"`
		SendAvatar    bool   `json:"send_avatar"`
	}
	_ = json.Unmarshal([]byte(rawArgs), &args)
	doAnalyze := args.AnalyzeAvatar == nil || *args.AnalyzeAvatar

	if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
		return ToolResult{Success: true, Content: "（沙盒模式无真实 QQ 资料卡与头像接口）"}
	}

	uid, gid, ambigMsg, err := resolveProfileTargetUID(ctx, deps, tc, args.Target)
	if ambigMsg != "" {
		return ToolResult{Success: false, Error: "ambiguous_target", Content: ambigMsg}
	}
	if err != nil || uid <= 0 {
		msg := "未找到目标用户"
		if err != nil {
			msg = err.Error()
		}
		return ToolResult{Success: false, Error: "target_not_found", Content: msg}
	}

	prof, pErr := deps.Gateway.GetUserProfile(ctx, gid, uid)
	if pErr != nil && prof.AvatarURL == "" {
		prof = gateway.QQUserProfile{
			UserID:    uid,
			AvatarURL: fmt.Sprintf("https://q1.qlogo.cn/g?b=qq&nk=%d&s=640", uid),
		}
	}
	lines := formatQQProfileSummary(prof)
	if pErr != nil {
		lines = append(lines, fmt.Sprintf("提示：拉取 QQ 资料接口出现部分异常（%v），已继续尝试读取公开高清头像。", pErr))
	}

	displayName := prof.Card
	if displayName == "" {
		displayName = prof.Nickname
	}
	if displayName == "" {
		displayName = strconv.FormatInt(uid, 10)
	}

	// 拉取 640px 高清 QQ 头像（自动保存 [img:XXX] 索引并识图解读）
	if doAnalyze || args.SendAvatar {
		avatarURLs := []string{fmt.Sprintf("https://q1.qlogo.cn/g?b=qq&nk=%d&s=640", uid)}
		if prof.AvatarURL != "" && prof.AvatarURL != avatarURLs[0] {
			avatarURLs = append(avatarURLs, prof.AvatarURL)
		}
		var imgData []byte
		var imgMime string
		var dlErr error
		for _, u := range avatarURLs {
			d, m, e := downloadPublicMedia(ctx, u, parsedImageMaxBytes)
			if e == nil && len(d) > 0 {
				imgData, imgMime, dlErr = d, m, nil
				break
			}
			dlErr = e
		}
		if len(imgData) > 0 {
			var savedPath string
			if deps.ImageStore != nil {
				if tag, absPath := deps.ImageStore.SaveWithSource(tc.ChatID, imgData, imgMime, "QQ头像:"+displayName); tag != "" {
					savedPath = absPath
					lines = append(lines, "高清头像图片索引："+tag+"（可供画图、存自设或发图直接引用）")
				}
			}
			if doAnalyze && deps.LLMClient != nil && (deps.Config == nil || deps.Config.GetModelConfig().LLMNativeVisionEnabled) {
				if desc, vErr := summarizeAvatarWithLLM(ctx, deps.LLMClient, displayName, imgData, imgMime); vErr == nil && desc != "" {
					lines = append(lines, "【头像画面解读】\n"+desc)
				} else if vErr != nil {
					lines = append(lines, fmt.Sprintf("提示：头像已拉取但视觉解读暂时失败（%v）。", vErr))
				}
			}
			if args.SendAvatar && savedPath != "" {
				if err := deps.Gateway.SendLocalImage(ctx, tc.ChatID, tc.Mode, savedPath, 0); err != nil {
					lines = append(lines, "发送头像原图失败："+err.Error())
				} else {
					lines = append(lines, "已将该高清头像原图发送到当前聊天。")
				}
			}
		} else if dlErr != nil {
			lines = append(lines, fmt.Sprintf("提示：拉取 QQ 高清头像失败（%v）。", dlErr))
		}
	}

	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}
