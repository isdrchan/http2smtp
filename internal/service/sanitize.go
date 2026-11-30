package service

import "bytes"

// SanitizeJSON 清洗客户端提交的原始 JSON 文本，处理字符串字面量内
// "未转义的控制字符"（真实字节 0x0A 换行 / 0x0D 回车 / 0x09 制表符等），
// 避免标准库 json.Unmarshal 因非法控制字符而解析失败。
//
// 【边界说明】（重点：不破坏合法转义序列）
//  1. 合法转义序列原样保留：\" \\ \/ \b \f \n \r \t \uXXXX。
//     例如文本中的两个字符 `\` + `n`（合法转义）不会被改动；
//     只有"裸"的换行字节 0x0A 才会被改写为文本 `\n`；
//  2. 仅处理字符串字面量内部（一对双引号之间）的控制字符；
//     字符串外部的 0x0A/0x0D/0x09/0x20 是 JSON 合法空白符，原样保留；
//  3. 非法转义序列（如 `\x`）改写为 `\\x`（把反斜杠转义成字面反斜杠），
//     使整体 JSON 变为合法，语义与客户端原始意图一致；
//  4. 多字节 UTF-8 字符（字节 >= 0x80）原样透传，不受影响；
//  5. 字符串外的其他控制字符与残缺的 \uXXXX 不做修复，
//     交由 json.Unmarshal 返回明确错误（真正的非法负载无法安全猜测）。
func SanitizeJSON(raw []byte) string {
	var sb bytes.Buffer
	sb.Grow(len(raw) + 64)
	inString := false // 是否处于字符串字面量内部

	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case !inString:
			// 字符串外部：只关注进入字符串的引号，其余（含合法空白）原样保留
			if c == '"' {
				inString = true
			}
			sb.WriteByte(c)

		case c == '"':
			// 字符串结束
			inString = false
			sb.WriteByte(c)

		case c == '\\':
			// 转义起始：合法转义序列整体保留；非法/残缺则把反斜杠本身转义
			if i+1 < len(raw) && isJSONEscapable(raw[i+1]) {
				sb.WriteByte(c)
				sb.WriteByte(raw[i+1])
				i++ // 跳过已消费的第二个字符
			} else {
				sb.WriteString(`\\`)
			}

		case c < 0x20:
			// 字符串内的裸控制字符：改写为对应转义序列，其余控制字符替换为空格
			switch c {
			case '\n': // 裸换行 0x0A → 文本 \n
				sb.WriteString(`\n`)
			case '\r': // 裸回车 0x0D → 文本 \r
				sb.WriteString(`\r`)
			case '\t': // 裸制表符 0x09 → 文本 \t
				sb.WriteString(`\t`)
			case '\b':
				sb.WriteString(`\b`)
			case '\f':
				sb.WriteString(`\f`)
			default:
				sb.WriteByte(' ')
			}

		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

// isJSONEscapable 判断字节是否可作为 JSON 转义序列的第二个字符（RFC 8259）
func isJSONEscapable(c byte) bool {
	switch c {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't', 'u':
		return true
	}
	return false
}
