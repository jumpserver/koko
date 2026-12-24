package model

type HeartbeatData struct {
	SessionOnlineIds []string         `json:"sessions"`
	CommandAmounts   map[string]int64 `json:"command_amounts,omitempty"`
	SessionOnline    int              `json:"session_online"`
	CpuUsed          float64          `json:"cpu_load"`
	MemoryUsed       float64          `json:"memory_used"`
	DiskUsed         float64          `json:"disk_used"`
}
