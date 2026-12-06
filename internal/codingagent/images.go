package codingagent

import (
	"github.com/Pi-in-Go/PiG/agent"
	"github.com/Pi-in-Go/PiG/internal/imageprocessing"
)

func NormalizeToolResultImages(result agent.AgentToolResult, autoResize bool) agent.AgentToolResult {
	return imageprocessing.NormalizeToolResultImages(result, autoResize)
}

func DetectSupportedImageMimeType(data []byte) string {
	return imageprocessing.DetectSupportedImageMimeType(data)
}
