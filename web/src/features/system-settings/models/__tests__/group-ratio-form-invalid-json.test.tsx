/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import assert from 'node:assert/strict'
import { test } from 'node:test'

import { Window } from 'happy-dom'

// B11 回归：JSON 校验失败时必须 toast 提示并拦截保存——
// groupsRef.saveChanges() 与 onSave 都不被调用；修复 JSON 后才能保存。
test(
  'group ratio form blocks save when JSON validation fails',
  { timeout: 60000 },
  async () => {
    const window = new Window()
    const globals = {
      window,
      document: window.document,
      navigator: window.navigator,
      HTMLElement: window.HTMLElement,
      Node: window.Node,
      Element: window.Element,
      MutationObserver: window.MutationObserver,
      getComputedStyle: window.getComputedStyle,
      requestAnimationFrame: window.requestAnimationFrame,
      cancelAnimationFrame: window.cancelAnimationFrame,
      IS_REACT_ACT_ENVIRONMENT: true,
    }
    const originals = Object.keys(globals).map(
      (key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const
    )
    for (const [key, value] of Object.entries(globals)) {
      // writable：其他测试文件会给同名全局（如 IS_REACT_ACT_ENVIRONMENT）直接赋值，
      // 只读属性在合并运行时会抛 Attempted to assign to readonly property。
      Object.defineProperty(globalThis, key, {
        configurable: true,
        writable: true,
        value,
      })
    }

    let apiInstance: {
      defaults: { adapter?: unknown }
    } | null = null
    let toastInstance: { error: (...args: unknown[]) => unknown } | null = null
    let originalAdapter: unknown
    let originalToastError: unknown
    let cleanup: (() => Promise<void>) | null = null

    try {
      const { act } = await import('react')
      const { createRoot } = await import('react-dom/client')
      const { QueryClient, QueryClientProvider, notifyManager } =
        await import('@tanstack/react-query')
      const { useForm } = await import('react-hook-form')
      const { zodResolver } = await import('@hookform/resolvers/zod')
      const z = await import('zod')
      const { createInstance } = await import('i18next')
      const { I18nextProvider } = await import('react-i18next')
      const apiModule = await import('@/lib/api')
      apiInstance = apiModule.api as unknown as {
        defaults: { adapter?: unknown }
      }
      const toastModule = await import('sonner')
      toastInstance = toastModule.toast as unknown as {
        error: (...args: unknown[]) => unknown
      }
      const { SettingsPageProvider } =
        await import('@/features/system-settings/components/settings-page-context')
      const { GroupRatioForm } = await import('../group-ratio-form')

      if (!apiInstance || !toastInstance) {
        throw new Error('required modules failed to load')
      }
      const api = apiInstance
      const toast = toastInstance

      // 与生产 createGroupSchema 同义的 JSON 字符串校验（测试内等价构造）
      const jsonStringField = z.string().refine(
        (value) => {
          try {
            JSON.parse(value)
            return true
          } catch {
            return false
          }
        },
        { message: 'Invalid JSON' }
      )
      const schema = z.object({
        GroupRatio: jsonStringField,
        TopupGroupRatio: z.string(),
        UserUsableGroups: z.string(),
        GroupGroupRatio: z.string(),
        AutoGroups: z.string(),
        DefaultUseAutoGroup: z.boolean(),
        DisplayUserSelfGroup: z.boolean(),
        GroupSpecialUsableGroup: z.string(),
        UserGroupVisibleGroups: z.string(),
      })

      let toastErrors = 0
      originalToastError = toast.error
      toast.error = (..._args: unknown[]) => {
        toastErrors += 1
        return '1'
      }

      originalAdapter = api.defaults.adapter
      api.defaults.adapter = async (config: {
        url?: string
        data?: unknown
      }) => ({
        config,
        data: { success: true, data: [] },
        headers: {},
        status: 200,
        statusText: 'OK',
      })

      const queryClient = new QueryClient({
        defaultOptions: {
          queries: { retry: false },
          mutations: { retry: false },
        },
      })
      notifyManager.setScheduler((callback) => callback())
      const i18n = createInstance()
      await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })

      const actionsDiv = document.createElement('div')
      document.body.append(actionsDiv)

      let onSaveCalls = 0
      const formRef: {
        current: {
          setValue: (k: string, v: unknown, o?: object) => void
        } | null
      } = { current: null }

      function Harness() {
        const form = useForm({
          resolver: zodResolver(schema),
          defaultValues: {
            GroupRatio: '{}',
            TopupGroupRatio: '{}',
            UserUsableGroups: '{}',
            GroupGroupRatio: '{}',
            AutoGroups: '[]',
            DefaultUseAutoGroup: false,
            DisplayUserSelfGroup: false,
            GroupSpecialUsableGroup: '{}',
            UserGroupVisibleGroups: '{}',
          },
        })
        formRef.current = form as unknown as {
          setValue: (k: string, v: unknown, o?: object) => void
        }
        return (
          <SettingsPageProvider actionsContainer={actionsDiv}>
            <GroupRatioForm
              form={form as never}
              onSave={async () => {
                onSaveCalls += 1
                return true
              }}
              isSaving={false}
            />
          </SettingsPageProvider>
        )
      }

      const container = document.createElement('div')
      document.body.append(container)
      const root = createRoot(container)
      cleanup = async () => {
        await act(async () => root.unmount())
        container.remove()
        actionsDiv.remove()
        window.close()
        queryClient.clear()
        notifyManager.setScheduler((callback) => setTimeout(callback, 0))
      }
      await act(async () => {
        root.render(
          <QueryClientProvider client={queryClient}>
            <I18nextProvider i18n={i18n}>
              <Harness />
            </I18nextProvider>
          </QueryClientProvider>
        )
      })

      // 确定性等待：按可观测状态（toast 计数 / onSave 计数）轮询，替代固定 60ms sleep。
      const waitFor = async (predicate: () => boolean, label: string) => {
        const deadline = Date.now() + 5000
        while (!predicate()) {
          if (Date.now() > deadline) {
            assert.fail(`timed out waiting for ${label}`)
          }
          await act(async () => {
            await new Promise((resolve) => setTimeout(resolve, 5))
          })
        }
      }

      const saveButton = () =>
        [...actionsDiv.querySelectorAll('button')].find(
          (button) => button.textContent === 'Save group ratios'
        )
      assert.ok(saveButton(), 'save button must render in the actions portal')

      // 1. 写入非法 JSON（置 dirty）→ 保存必须被拦
      await act(async () => {
        formRef.current?.setValue('GroupRatio', '{broken', {
          shouldDirty: true,
        })
      })
      await act(async () => {
        saveButton()?.dispatchEvent(
          new window.MouseEvent('click', { bubbles: true }) as never
        )
      })
      await waitFor(() => toastErrors >= 1, 'error toast for invalid JSON')
      assert.equal(onSaveCalls, 0, 'invalid JSON must not call onSave')
      assert.ok(toastErrors >= 1, 'invalid JSON must show an error toast')

      // 2. 修复为合法 JSON → 保存成功
      await act(async () => {
        formRef.current?.setValue('GroupRatio', '{"a":1}', {
          shouldDirty: true,
        })
      })
      await act(async () => {
        saveButton()?.dispatchEvent(
          new window.MouseEvent('click', { bubbles: true }) as never
        )
      })
      await waitFor(() => onSaveCalls >= 1, 'onSave for valid JSON')
      assert.equal(onSaveCalls, 1, 'valid JSON must call onSave exactly once')
    } finally {
      if (cleanup) {
        await cleanup()
      }
      if (apiInstance) {
        apiInstance.defaults.adapter = originalAdapter
      }
      if (toastInstance) {
        toastInstance.error = originalToastError as never
      }
      for (const [key, descriptor] of originals) {
        if (descriptor) {
          Object.defineProperty(globalThis, key, descriptor)
        } else {
          delete (globalThis as Record<string, unknown>)[key]
        }
      }
    }
  }
)
