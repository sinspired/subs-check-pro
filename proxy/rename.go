package proxies

import (
	"strconv"
	"strings"
	"sync"

	"github.com/sinspired/subs-check-pro/v3/config"
)

var (
	counter     = make(map[string]int)
	counterLock = sync.Mutex{}
)

func Rename(name, countryCodeTag string) string {
	flag := CountryCodeToFlag(name)

	key, label := name, name
	if config.GlobalConfig.EnhancedTag {
		if countryCodeTag != "" {
			key, label = countryCodeTag, countryCodeTag
		} else if name != "" {
			// 添加 "ˣ" 角标, 例如: "HKˣ", 以做区分
			label = name + "ˣ"
			key = label
		}
	}

	counterLock.Lock()
	counter[key]++
	n := counter[key]
	counterLock.Unlock()

	return flag + label + "_" + strconv.Itoa(n)
}

// RenameWithFlagCode 与 Rename 保持相同的标签/计数语义，但将国旗代码独立传入。
// Rename 的第一个参数仍是显示名称；这可避免国家全名无法转换国旗，也避免 Country 为空但标签已有代码时落回海盗旗。
func RenameWithFlagCode(name, flagCode, countryCodeTag string) string {
	flag := CountryCodeToFlag(flagCode)

	key, label := name, name
	if label == "" && countryCodeTag != "" {
		key, label = countryCodeTag, countryCodeTag
	}
	if config.GlobalConfig.EnhancedTag {
		if countryCodeTag != "" {
			key, label = countryCodeTag, countryCodeTag
		} else if name != "" {
			label = name + "ˣ"
			key = label
		}
	}

	counterLock.Lock()
	counter[key]++
	n := counter[key]
	counterLock.Unlock()

	return flag + label + "_" + strconv.Itoa(n)
}

// ResetRenameCounter 将所有计数器重置为 0
func ResetRenameCounter() {
	counterLock.Lock()
	defer counterLock.Unlock()

	counter = make(map[string]int)
}

func CountryCodeToFlag(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
		return "🏴‍☠"
	}

	return string([]rune{
		rune(code[0]-'A') + 0x1F1E6,
		rune(code[1]-'A') + 0x1F1E6,
	})
}
