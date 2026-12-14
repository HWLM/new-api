/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/

// Keep this text byte-for-byte equivalent to DefaultTestRouteRulesText in
// relay/channel/claude/pure_claude_test_route.go.
export const DEFAULT_TEST_ROUTE_RULES = `# 每行一条 Go 正则（RE2），任意一行命中即判定为测试请求；多条件行写 minN: 正则1 ;; 正则2 ...（N 为 2-9，至少 N 条命中）；正则内不要出现 " ;; "（它是多条件分隔符，无转义写法）；最多 100 条有效规则（不含注释和空行），总长度不超过 16KB；# 开头为注释，空行忽略
(?s)(?:(?:不允许|不要|不许|不能|禁止)(?:联网|上网|搜索).{0,200}(?:如果|若).{0,20}(?:你)?(?:不)?知道|(?:no internet|without searching|do not (?:use the web|search)).{0,200}if you (?:do not|don't) know)
(?s)(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff).{0,300}(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you)
(?s)(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you).{0,300}(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff)
(?s)(?:名字|名称|name).{0,30}(?:加|加上|add).{0,20}(?:符号|横线|dash|-)
min2: 你是谁|你究竟是谁|你的身份|what are you|who are you ;; 模型名称|模型版本|什么模型|哪个模型|什么版本|model name|model version|which model|what model ;; 哪家公司开发|哪家公司|谁开发的|谁开发|开发你|制作你|which company|who (?:made|created|developed|trained) you|developed by`

function splitTrimmedLines(text: string): string[] {
  return text.replace(/\r\n/g, '\n').replace(/\r/g, '\n').split('\n').map((line) => line.trim())
}

function meaningfulLines(text: string): string[] {
  return splitTrimmedLines(text).filter(
    (line) => line !== '' && !line.startsWith('#')
  )
}

export function testRouteRulesEquivalentToDefault(text: string): boolean {
  const got = meaningfulLines(text)
  const want = meaningfulLines(DEFAULT_TEST_ROUTE_RULES)
  if (got.length !== want.length) return false
  return got.every((line, index) => line === want[index])
}

export function normalizeTestRouteRulesForStorage(text: string): string {
  const trimmed = splitTrimmedLines(text).join('\n').trim()
  if (trimmed === '') return ''
  if (testRouteRulesEquivalentToDefault(trimmed)) return ''
  return trimmed
}

export function isDefaultTestRouteRules(text: string): boolean {
  return normalizeTestRouteRulesForStorage(text) === ''
}
