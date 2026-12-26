package config

import "strings"

// StatusPullConfig 汇总主人电脑状态按需拉取配置（供线程安全快照读取）。
type StatusPullConfig struct {
	Enabled  bool
	URL      string
	Token    string
	Timeout  float64
	CacheTTL float64
}

func cloneInt64Slice(in []int64) []int64 {
	if len(in) == 0 {
		return nil
	}
	out := make([]int64, len(in))
	copy(out, in)
	return out
}

func cloneIntSlice(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	out := make([]int, len(in))
	copy(out, in)
	return out
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneTargetLocked(in TargetConfig) TargetConfig {
	out := TargetConfig{
		QQ:                  in.QQ,
		Groups:              cloneInt64Slice(in.Groups),
		Whitelist:           cloneInt64Slice(in.Whitelist),
		BotQQs:              cloneInt64Slice(in.BotQQs),
		CommonActiveMembers: cloneStringSlice(in.CommonActiveMembers),
	}
	if len(in.GroupMembers) > 0 {
		out.GroupMembers = make(map[string]GroupMembers, len(in.GroupMembers))
		for k, gm := range in.GroupMembers {
			out.GroupMembers[k] = GroupMembers{
				Bots:  cloneStringSlice(gm.Bots),
				Users: cloneStringSlice(gm.Users),
			}
		}
	}
	return out
}

// GetRobotName 线程安全读取机器人昵称。
func (c *Config) GetRobotName() string {
	if c == nil {
		return "幽夜"
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if strings.TrimSpace(c.RobotName) == "" {
		return "幽夜"
	}
	return c.RobotName
}

// GetMasterName 线程安全读取主人称呼。
func (c *Config) GetMasterName() string {
	if c == nil {
		return "主人"
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.MasterName
}

// GetIdentity 线程安全读取 (机器人昵称, 主人称呼)。
func (c *Config) GetIdentity() (robotName, masterName string) {
	if c == nil {
		return "幽夜", "主人"
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	robotName = c.RobotName
	if strings.TrimSpace(robotName) == "" {
		robotName = "幽夜"
	}
	return robotName, c.MasterName
}

// GetMasterQQ 线程安全读取主人 QQ。
func (c *Config) GetMasterQQ() int64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Target.QQ
}

// GetTargetConfig 线程安全读取 TargetConfig 深拷贝快照。
func (c *Config) GetTargetConfig() TargetConfig {
	if c == nil {
		return TargetConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneTargetLocked(c.Target)
}

// GetAPIConfig 线程安全读取 APIConfig 快照。
func (c *Config) GetAPIConfig() APIConfig {
	if c == nil {
		return APIConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.API
}

// GetModelConfig 线程安全读取 ModelConfig 快照。
func (c *Config) GetModelConfig() ModelConfig {
	if c == nil {
		return ModelConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Model
}

// GetTimingConfig 线程安全读取 TimingConfig 快照。
func (c *Config) GetTimingConfig() TimingConfig {
	if c == nil {
		return TimingConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Timing
}

// GetDiaryConfig 线程安全读取 DiaryConfig 快照。
func (c *Config) GetDiaryConfig() DiaryConfig {
	if c == nil {
		return DiaryConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Diary
}

// GetRAGConfig 线程安全读取 RAGConfig 快照。
func (c *Config) GetRAGConfig() RAGConfig {
	if c == nil {
		return RAGConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.RAG
}

// GetJargonConfig 线程安全读取 JargonConfig 深拷贝快照。
func (c *Config) GetJargonConfig() JargonConfig {
	if c == nil {
		return JargonConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.Jargon
	out.InferThresholds = cloneIntSlice(c.Jargon.InferThresholds)
	return out
}

// GetReplyStyleConfig 线程安全读取 ReplyStyleConfig 快照。
func (c *Config) GetReplyStyleConfig() ReplyStyleConfig {
	if c == nil {
		return ReplyStyleConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ReplyStyle
}

// GetEnergyConfig 线程安全读取 EnergyConfig 快照。
func (c *Config) GetEnergyConfig() EnergyConfig {
	if c == nil {
		return EnergyConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Energy
}

// GetAttentionConfig 线程安全读取 AttentionConfig 深拷贝快照。
func (c *Config) GetAttentionConfig() AttentionConfig {
	if c == nil {
		return AttentionConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.Attention
	out.Keywords = cloneStringSlice(c.Attention.Keywords)
	return out
}

// GetDailyJobsConfig 线程安全读取 DailyJobsConfig 深拷贝快照。
func (c *Config) GetDailyJobsConfig() DailyJobsConfig {
	if c == nil {
		return DailyJobsConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.DailyJobs
	out.SignGroups = cloneInt64Slice(c.DailyJobs.SignGroups)
	out.BlacklistUsers = cloneInt64Slice(c.DailyJobs.BlacklistUsers)
	return out
}

// GetDailyPosterConfig 线程安全读取 DailyPosterConfig 深拷贝快照。
func (c *Config) GetDailyPosterConfig() DailyPosterConfig {
	if c == nil {
		return DailyPosterConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.DailyPoster
	out.Groups = cloneInt64Slice(c.DailyPoster.Groups)
	return out
}

// GetGitHubMonitorConfig 线程安全读取 GitHubMonitorConfig 深拷贝快照。
func (c *Config) GetGitHubMonitorConfig() GitHubMonitorConfig {
	if c == nil {
		return GitHubMonitorConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.GitHubMonitor
	out.Repos = cloneStringSlice(c.GitHubMonitor.Repos)
	return out
}

// GetStatusPullConfig 线程安全读取主人电脑状态拉取配置快照。
func (c *Config) GetStatusPullConfig() StatusPullConfig {
	if c == nil {
		return StatusPullConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return StatusPullConfig{
		Enabled:  c.StatusPullEnabled,
		URL:      c.StatusPullURL,
		Token:    c.StatusPullToken,
		Timeout:  c.StatusPullTimeout,
		CacheTTL: c.StatusPullCacheTTL,
	}
}
