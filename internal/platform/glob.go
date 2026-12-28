// 本文件提供按路径分量匹配通配符（含跨目录 **）的工具函数。
// This file provides segment-wise path glob matching supporting recursive "**" wildcards.

package platform

import "path"

// MatchPathGlob 按路径分量调用 path.Match。独立的双星号可以匹配零个或多个分量，
// 普通通配符不会跨目录。
// It matches path segments using path.Match; standalone "**" matches zero or more segments,
// while ordinary wildcards never cross directory boundaries.
func MatchPathGlob(pattern, file []string) bool {
	patternIndex, fileIndex := 0, 0
	// star 记录最近一次遇到的 "**" 在 pattern 中的下标（-1 表示尚未出现），
	// starEnd 记录该 "**" 当前已吞并到的 file 分量位置。
	// star stores the index of the most recent "**" in pattern (-1 if none yet);
	// starEnd tracks how many file segments that "**" has currently consumed.
	star, starEnd := -1, 0
	for fileIndex < len(file) {
		if patternIndex < len(pattern) {
			part := pattern[patternIndex]
			if part == "**" {
				// 先让 "**" 匹配零个分量并继续尝试后续模式；若后续失配再回溯扩张。
				// Initially let "**" match zero segments; backtrack to consume more if the suffix fails.
				star, starEnd = patternIndex, fileIndex
				patternIndex++
				continue
			}
			// 单分量匹配不跨 '/'；若模式语法无效，path.Match 返回错误并视为不匹配。
			// Single-segment match cannot cross '/'; invalid pattern syntax returns an error treated as no match.
			if ok, _ := path.Match(part, file[fileIndex]); ok {
				patternIndex++
				fileIndex++
				continue
			}
		}
		if star == -1 {
			return false
		}
		// 双星号先按空串尝试。后缀失配时，让最近的双星号多吞一个分量并重新匹配后缀。
		// When the suffix fails after a "**", expand the most recent "**" by one segment and retry the suffix.
		starEnd++
		fileIndex, patternIndex = starEnd, star+1
	}
	// 路径已耗尽，剩下的模式只有全部为双星号时才可能匹配。
	// Once file segments are exhausted, the remaining pattern matches only if it consists solely of "**".
	for patternIndex < len(pattern) && pattern[patternIndex] == "**" {
		patternIndex++
	}
	return patternIndex == len(pattern)
}
