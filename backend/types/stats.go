package types

// ProjectStats holds aggregated token usage for a project.
type ProjectStats struct {
	TotalTasks           int          `json:"total_tasks"`
	TotalPromptTokens    int          `json:"total_prompt_tokens"`
	TotalCacheTokens     int          `json:"total_cache_tokens"`
	TotalProcessedTokens int          `json:"total_processed_tokens"`
	TotalGeneratedTokens int          `json:"total_generated_tokens"`
	AvgPromptTps         float64      `json:"avg_prompt_tps"`
	AvgGenerationTps     float64      `json:"avg_generation_tps"`
	TotalPowerKwh        float64      `json:"total_power_kwh"` // kWh
	ByModel              []ModelStats `json:"by_model"`
	TotalCost            float64      `json:"total_cost"` // USD (API + electricity)
}

// ModelStats holds token usage aggregated by provider/model.
type ModelStats struct {
	ModelName        string  `json:"model_name"`
	ProviderName     string  `json:"provider_name,omitempty"`
	PromptTokens     int     `json:"prompt_tokens"`
	CacheTokens      int     `json:"cache_tokens"`
	ProcessedTokens  int     `json:"processed_tokens"`
	GeneratedTokens  int     `json:"generated_tokens"`
	AvgPromptTps     float64 `json:"avg_prompt_tps"`
	AvgGenerationTps float64 `json:"avg_generation_tps"`
	PredictedMs      int64   `json:"predicted_ms"` // Cumulative generation time in milliseconds
	PowerKwh         float64 `json:"power_kwh"`    // kWh
	TaskCount        int     `json:"task_count"`
	Cost             float64 `json:"cost"` // USD (API + electricity)
}
