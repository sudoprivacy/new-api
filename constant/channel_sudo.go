// sudoapi: Official Seedance task adaptor.

package constant

import (
	"github.com/samber/lo"
)

const (
	ChannelTypeSudoBase  = 10000
	ChannelTypeSeedance  = 10001
	ChannelTypeTypesafe  = 10002
	ChannelTypeClaudeSDK = 10003
)

const (
	APITypeClaudeSDK = 10003
)

func IsClaudeChannelType(channelType int) bool {
	return channelType == ChannelTypeAnthropic || channelType == ChannelTypeClaudeSDK
}

var ChannelBaseURLs map[int]string

func init() {
	ChannelBaseURLs = lo.SliceToMapI(channelBaseURLs, func(url string, i int) (int, string) { return i, url })

	ChannelTypeNames[ChannelTypeSeedance] = "Seedance"
	ChannelBaseURLs[ChannelTypeSeedance] = "https://ark.cn-beijing.volces.com"

	// sudoapi: Typesafe adaptor.
	ChannelTypeNames[ChannelTypeTypesafe] = "TypeSafe"
	ChannelBaseURLs[ChannelTypeTypesafe] = "https://api.typesafe.ai"

	ChannelTypeNames[ChannelTypeClaudeSDK] = "Claude SDK"
	ChannelBaseURLs[ChannelTypeClaudeSDK] = ""
}
