package proto

// SpeedTestResult 本机与目标服务器之间的无落盘网络测速结果。
type SpeedTestResult struct {
	Target            string  `json:"target"`
	Host              string  `json:"host"`
	RTTMinMs          float64 `json:"rttMinMs"`
	RTTAvgMs          float64 `json:"rttAvgMs"`
	RTTMaxMs          float64 `json:"rttMaxMs"`
	JitterMs          float64 `json:"jitterMs"`
	UploadSingleBps   int64   `json:"uploadSingleBps"`
	UploadMultiBps    int64   `json:"uploadMultiBps"`
	Streams           int     `json:"streams"`
	ConfiguredStreams int     `json:"configuredStreams"`
	MultiGain         float64 `json:"multiGain"`
	DownloadBps       int64   `json:"downloadBps"`
	DurationMs        int64   `json:"durationMs"`
	Advice            string  `json:"advice,omitempty"`
}
