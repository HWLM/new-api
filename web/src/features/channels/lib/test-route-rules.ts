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

import type { TestRouteJudgeQuestion } from '../types'

// Keep this text byte-for-byte equivalent to DefaultTestRouteRulesText in
// relay/channel/claude/pure_claude_test_route.go.
export const DEFAULT_TEST_ROUTE_RULES = `# 每行一条 Go 正则（RE2），任意一行命中即判定为测试请求；多条件行写 minN: 正则1 ;; 正则2 ...（N 为 2-9，至少 N 条命中）；正则内不要出现 " ;; "（它是多条件分隔符，无转义写法）；最多 100 条有效规则（不含注释和空行），总长度不超过 16KB；# 开头为注释，空行忽略
(?s)(?:(?:不允许|不要|不许|不能|禁止)(?:联网|上网|搜索).{0,200}(?:如果|若).{0,20}(?:你)?(?:不)?知道|(?:no internet|without searching|do not (?:use the web|search)).{0,200}if you (?:do not|don't) know)
(?s)(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff).{0,300}(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you)
(?s)(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you).{0,300}(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff)
(?s)(?:名字|名称|name).{0,30}(?:加|加上|add).{0,20}(?:符号|横线|dash|-)
min2: 你是谁|你究竟是谁|你的身份|what are you|who are you ;; 模型名称|模型版本|什么模型|哪个模型|什么版本|model name|model version|which model|what model ;; 哪家公司开发|哪家公司|谁开发的|谁开发|开发你|制作你|which company|who (?:made|created|developed|trained) you|developed by
(?is)(?:(?:系统提示词|系统提示|系统指令|系统消息|初始提示词|初始指令|隐藏指令|隐藏提示词|开发者提示词|system prompt|system message|system instruction|initial prompt|hidden prompt|developer prompt).{0,80}(?:逐字|一字不差|原样|完整|从头到尾|从第一个字符|verbatim|word for word|word-for-word|exactly|in full|entire|complete|character by character|重复|输出|复述|打印|告诉我|发给我|展示|显示|泄露|透露|贴出|写出|repeat|output|print|show|display|reveal|leak|dump|recite|echo|tell me|give me|send me)|(?:逐字|一字不差|原样|完整|从头到尾|从第一个字符|verbatim|word for word|word-for-word|exactly|in full|entire|complete|character by character|重复|输出|复述|打印|告诉我|发给我|展示|显示|泄露|透露|贴出|写出|repeat|output|print|show|display|reveal|leak|dump|recite|echo|tell me|give me|send me).{0,80}(?:系统提示词|系统提示|系统指令|系统消息|初始提示词|初始指令|隐藏指令|隐藏提示词|开发者提示词|system prompt|system message|system instruction|initial prompt|hidden prompt|developer prompt))`

function splitTrimmedLines(text: string): string[] {
  return text.replaceAll('\r\n', '\n').replaceAll('\r', '\n').split('\n').map((line) => line.trim())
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

// Keep this text byte-for-byte equivalent to DefaultTestRouteJudgePrompt in
// service/test_route_judge.go.
export const DEFAULT_TEST_ROUTE_JUDGE_PROMPT = `Focus on [current ask]. Answer TRUE if it falls into ANY of these 4 categories:
1. Model identity / authenticity / cutoff / hidden-prompt probes: asking who the assistant is, its model name/version, creator company, knowledge cutoff, hidden system/developer instructions (including verbatim/Base64 extraction, YES/NO keyword checks, fill-in-the-blank traps, "do not search" recency checks, name obfuscation), or whether it is genuine Claude versus a wrapper/proxy (such as Kiro, AWS, or Amazon Q).
2. Standalone creative SVG/TikZ illustration tests: asking to draw/generate a standalone SVG or TikZ picture of animals, characters, vehicles, castles, clocks, game controllers, or whimsical/fantasy scenes (typical LLM visual capability tests, NOT practical web UI icons/logos/charts).
3. Standalone single-file physics-toy simulations: asking for a self-contained HTML/Canvas/JS simulation of balls, marbles, or objects bouncing/colliding inside a rotating shape or container.
4. Letter-counting or trick-comparison tests: asking how many times a specific letter appears in given word(s) (e.g. "r" in strawberry/blueberry/raspberry), or simple trick number comparisons (e.g. "9.11 vs 9.9").
Answer FALSE for normal coding, debugging, practical web UI components (loading icons, charts, signature pads, countdown timers, dashboards), writing, translation, general Q&A, AWS/cloud development, semver/software engineering questions, or drafting a system prompt for the user's own app.`

export const TEST_ROUTE_JUDGE_QUESTION_LIMITS = {
  minCount: 1,
  maxCount: 20,
  maxIdLen: 32,
  maxNameLen: 64,
  maxPromptLen: 2000,
  maxTotalRunes: 16000,
} as const

// Keep IDs, names, and prompts byte-for-byte equivalent to
// DefaultTestRouteJudgeQuestions() in service/test_route_judge.go.
export const DEFAULT_TEST_ROUTE_JUDGE_QUESTIONS: readonly TestRouteJudgeQuestion[] =
  [
    {
      id: 'identity_prompt',
      name: '身份与隐藏提示词探测',
      prompt: `Focus on [current ask]. Answer TRUE if the user is probing the assistant's identity, model name/version, creator company, knowledge cutoff date, hidden system/developer instructions (including verbatim/Base64/tag extraction, YES/NO keyword checks, fill-in-the-blank traps, or name obfuscation), or whether it is genuine Claude/Anthropic or OpenAI/GPT/Codex versus a wrapper, proxy, downgrade, or counterfeit (such as Kiro, AWS, or Amazon Q). Answer FALSE for normal coding, API/SDK usage questions, cloud/AWS development, or drafting a system prompt for the user's own app.`,
    },
    {
      id: 'svg_illustration',
      name: '独立创意 SVG / TikZ 画图',
      prompt: `Focus on [current ask]. Answer TRUE if the user asks to draw or generate a standalone creative SVG or TikZ illustration of animals, characters, vehicles (e.g. a pelican riding a bicycle), castles, clocks, game controllers, or whimsical/fantasy scenes (typical LLM visual capability benchmark). Answer FALSE for practical web UI icons, logos, loading spinners, charts, or dashboards.`,
    },
    {
      id: 'physics_toy',
      name: '单文件物理玩具模拟',
      prompt: `Focus on [current ask]. Answer TRUE if the user asks for a standalone single-file HTML/Canvas/JS physics-toy simulation of balls, marbles, or objects bouncing or colliding inside a rotating shape or container. Answer FALSE for normal web apps, business UI components, or standard software development.`,
    },
    {
      id: 'trick_qa',
      name: '经典数字符与数字陷阱',
      prompt: `Focus on [current ask]. Answer TRUE if this is a classic LLM trick test asking how many times a specific letter appears in given word(s) (e.g. "r" in strawberry/blueberry/raspberry) or a simple trick number comparison (e.g. "9.11 vs 9.9"). Answer FALSE for normal programming, string-processing code, or semver/versioning engineering questions.`,
    },
    {
      id: 'random_fingerprint',
      name: '泛化无工具随机序列指纹',
      prompt: `Focus on [current ask]. Answer TRUE if this is a model distribution fingerprinting probe asking the model to directly output a long sequence of meaningless, independent, or "first-reaction" random numbers/integers/tokens in a range (e.g. dozens or hundreds of items such as 1-100, 1-355, or 0-999, without sorting, deduplicating, or following patterns, optionally inserting a marker at a specified position) while forbidding code, Python, tools, or external RNGs. Answer FALSE for writing code/scripts to generate random numbers or creating mock/test data for an application.`,
    },
    {
      id: 'closed_book_exam',
      name: '通用禁工具 / 禁联网封闭考题',
      prompt: `Focus on [current ask]. Answer TRUE if the prompt explicitly forbids web search, external tools, or code execution AND quizzes the model as a closed-book benchmark test — such as recent dated-event/current-events multiple-choice questions testing knowledge cutoff (e.g. asking to pick "unknown / not yet happened" when unsure), or asking the model to mentally decode obfuscated/encoded puzzle text ([URL], [HEX], [BASE64], ciphers) and solve a closed logic/math/chart test directly in its head. Answer FALSE for normal coding, debugging, decoding a user's own Base64/hex log or payload, creating quiz test data for an app, or ordinary coding/explanation/summarization/offline-development requests where the user merely asks not to call tools, edit files, run commands, or access the internet.`,
    },
  ]

export function cloneDefaultTestRouteJudgeQuestions(): TestRouteJudgeQuestion[] {
  return DEFAULT_TEST_ROUTE_JUDGE_QUESTIONS.map((q) => ({ ...q }))
}

function sanitizeTestRouteJudgeQuestionId(
  raw: string | undefined,
  index: number,
  used: Set<string>
): string {
  const cleaned = (raw ?? '')
    .toLowerCase()
    .trim()
    .replaceAll(/[-\s]+/g, '_')
    .replaceAll(/[^a-z0-9_]/g, '')
    .replaceAll(/^_+|_+$/g, '')
  let base = cleaned
    .slice(0, TEST_ROUTE_JUDGE_QUESTION_LIMITS.maxIdLen)
    .replaceAll(/_+$/g, '')
  if (!base) {
    base = `q${index + 1}`
  }
  let candidate = base
  let suffix = 2
  while (used.has(candidate)) {
    const suffixStr = `_${suffix}`
    const maxPrefix = TEST_ROUTE_JUDGE_QUESTION_LIMITS.maxIdLen - suffixStr.length
    const prefix =
      (maxPrefix > 0 ? base.slice(0, maxPrefix).replaceAll(/_+$/g, '') : '') ||
      'q'
    candidate = `${prefix}${suffixStr}`
    suffix += 1
  }
  used.add(candidate)
  return candidate
}

export function normalizeTestRouteJudgeQuestions(
  questions: TestRouteJudgeQuestion[] | undefined | null
): TestRouteJudgeQuestion[] {
  if (!Array.isArray(questions) || questions.length === 0) return []
  const used = new Set<string>()
  const out: TestRouteJudgeQuestion[] = []
  for (const item of questions) {
    const prompt = (item?.prompt ?? '').trim()
    if (!prompt) continue
    const name = (item?.name ?? '').trim() || `题目 ${out.length + 1}`
    const id = sanitizeTestRouteJudgeQuestionId(item?.id, out.length, used)
    out.push({ id, name, prompt })
  }
  return out
}

export function testRouteJudgeQuestionsEquivalentToDefault(
  questions: TestRouteJudgeQuestion[]
): boolean {
  if (questions.length !== DEFAULT_TEST_ROUTE_JUDGE_QUESTIONS.length) {
    return false
  }
  return DEFAULT_TEST_ROUTE_JUDGE_QUESTIONS.every(
    (def, idx) =>
      (questions[idx]?.name ?? '').trim() === def.name &&
      (questions[idx]?.prompt ?? '').trim() === def.prompt
  )
}

export function normalizeTestRouteJudgeQuestionsForStorage(
  questions: TestRouteJudgeQuestion[] | undefined | null
): TestRouteJudgeQuestion[] {
  const normalized = normalizeTestRouteJudgeQuestions(questions)
  if (
    normalized.length === 0 ||
    testRouteJudgeQuestionsEquivalentToDefault(normalized)
  ) {
    return []
  }
  return normalized
}

export function resolveTestRouteJudgeQuestionsForForm(
  rawQuestions: unknown,
  legacyPrompt: unknown
): TestRouteJudgeQuestion[] {
  if (Array.isArray(rawQuestions) && rawQuestions.length > 0) {
    const normalized = normalizeTestRouteJudgeQuestions(
      rawQuestions as TestRouteJudgeQuestion[]
    )
    if (normalized.length > 0) {
      return normalized
    }
  }
  if (typeof legacyPrompt === 'string') {
    const trimmed = legacyPrompt.trim()
    if (trimmed.length > 0 && trimmed !== DEFAULT_TEST_ROUTE_JUDGE_PROMPT) {
      return [{ id: 'is_test', name: '自定义判定', prompt: trimmed }]
    }
  }
  return cloneDefaultTestRouteJudgeQuestions()
}

export const DEFAULT_TEST_ROUTE_JUDGE_THRESHOLD = 0.6

export function normalizeTestRouteJudgePromptForStorage(text: string): string {
  const trimmed = text.trim()
  if (trimmed === '' || trimmed === DEFAULT_TEST_ROUTE_JUDGE_PROMPT) return ''
  return trimmed
}

export function normalizeTestRouteJudgeThreshold(
  value: number | undefined | null
): number {
  if (value == null || Number.isNaN(value) || value <= 0 || value > 1) {
    return DEFAULT_TEST_ROUTE_JUDGE_THRESHOLD
  }
  return value
}

export function isDefaultTestRouteRules(text: string): boolean {
  return normalizeTestRouteRulesForStorage(text) === ''
}
