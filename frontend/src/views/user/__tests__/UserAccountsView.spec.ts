import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import UserAccountsView from '../UserAccountsView.vue'
import type { UserAccount } from '@/api/userAccounts'

const { list, startClaude, finishClaude, update, remove, gateways, showSuccess, showError } = vi.hoisted(() => ({
  list: vi.fn(), startClaude: vi.fn(), finishClaude: vi.fn(), update: vi.fn(), remove: vi.fn(), gateways: vi.fn(), showSuccess: vi.fn(), showError: vi.fn()
}))
vi.mock('@/api/userAccounts', () => ({ userAccountsAPI: { list, startClaude, finishClaude, update, remove } }))
vi.mock('@/api/egressGateways', () => ({ egressGatewaysAPI: { list: gateways } }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess, showError }) }))
vi.mock('@/utils/format', () => ({ formatDateTime: (value: string) => value }))
vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { template: '<main><slot /></main>' } }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))

const account = (over: Partial<UserAccount> = {}): UserAccount => ({
  id: 1, name: 'Personal', platform: 'anthropic', type: 'oauth', status: 'active', paused: false, error_message: '', concurrency: 3,
  gateway_id: 7, gateway_name: 'Mac', requests_24h: 5, created_at: 'x', last_used_at: null, ...over
})
const mounted: ReturnType<typeof mount>[] = []
async function render() {
  const wrapper = mount(UserAccountsView, {
    global: {
      stubs: {
        BaseDialog: { props: ['show', 'title'], emits: ['close'], template: '<section v-if="show" role="dialog"><slot /><slot name="footer" /></section>' },
        RouterLink: { template: '<a><slot /></a>' }
      }
    }
  })
  mounted.push(wrapper)
  await flushPromises()
  return wrapper
}
beforeEach(() => {
  vi.clearAllMocks()
  list.mockResolvedValue({ items: [account()], disclosure_version: 'v1' })
  gateways.mockResolvedValue({ items: [{ id: 7, name: 'Mac', connected: true, exit_ip: '203.0.113.9' }, { id: 8, name: 'Off', connected: false, exit_ip: '' }], max: 3, image: 'i' })
})
afterEach(() => { mounted.splice(0).forEach(wrapper => wrapper.unmount()) })

describe('user accounts', () => {
  it('needs an online gateway', async () => {
    gateways.mockResolvedValue({ items: [{ id: 8, name: 'Off', connected: false, exit_ip: '' }], max: 3, image: 'i' })
    const wrapper = await render()
    expect(wrapper.get('[data-testid="add"]').attributes('disabled')).toBeDefined()
    expect(wrapper.text()).toContain('userAccounts.needGateway')
  })

  it('asks for consent, then signs in and adds the account', async () => {
    startClaude.mockResolvedValue({ auth_url: 'https://claude.ai/oauth', session_id: 's1' })
    finishClaude.mockRejectedValueOnce({ message: 'bad code' }).mockResolvedValueOnce(account({ id: 2, name: 'Work' }))
    const wrapper = await render()
    await wrapper.get('[data-testid="add"]').trigger('click')
    expect(wrapper.findAll('#account-gateway option')).toHaveLength(1)
    expect(wrapper.get('[data-testid="start"]').attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="accept"]').setValue(true)
    await wrapper.get('[data-testid="start"]').trigger('click')
    await flushPromises()
    expect(startClaude).toHaveBeenCalledWith(7)
    const link = wrapper.get('[data-testid="sign-in"]')
    expect(link.attributes('href')).toBe('https://claude.ai/oauth')
    expect(link.attributes('rel')).toContain('noopener')
    await wrapper.get('#account-code').setValue(' abc#st ')
    await wrapper.get('#account-name').setValue(' Work ')
    for (const bad of ['0', '101', 'x', '1.5']) {
      await wrapper.get('#account-concurrency').setValue(bad)
      await wrapper.get('[data-testid="finish"]').trigger('click')
      expect(wrapper.text()).toContain('userAccounts.concurrencyInvalid')
    }
    expect(finishClaude).not.toHaveBeenCalled()
    await wrapper.get('#account-concurrency').setValue('2')
    await wrapper.get('[data-testid="finish"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('bad code')
    await wrapper.get('[data-testid="finish"]').trigger('click')
    await flushPromises()
    expect(finishClaude).toHaveBeenLastCalledWith({ session_id: 's1', code: 'abc#st', name: 'Work', concurrency: 2, disclosure_version: 'v1' })
    expect(wrapper.find('[data-account-id="2"]').exists()).toBe(true)
    expect(wrapper.html()).not.toContain('abc#st')
  })

  it('pauses and removes', async () => {
    update.mockResolvedValue(account({ paused: true }))
    remove.mockRejectedValueOnce({ message: 'nope' }).mockResolvedValueOnce(undefined)
    const wrapper = await render()
    await wrapper.get('[data-testid="pause"]').trigger('click')
    await flushPromises()
    expect(update).toHaveBeenCalledWith(1, { paused: true })
    expect(wrapper.text()).toContain('userAccounts.paused')
    await wrapper.get('[data-testid="remove"]').trigger('click')
    await wrapper.get('[data-testid="confirm-remove"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('nope')
    await wrapper.get('[data-testid="confirm-remove"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-account-id="1"]').exists()).toBe(false)
  })

  it('shows accounts that lost their gateway or failed', async () => {
    list.mockResolvedValue({ items: [account({ gateway_name: '' }), account({ id: 2, status: 'error', error_message: 'expired' })], disclosure_version: 'v1' })
    const wrapper = await render()
    expect(wrapper.text()).toContain('userAccounts.noGateway')
    expect(wrapper.text()).toContain('expired')
  })

  it('reports a failed load', async () => {
    list.mockRejectedValueOnce({ message: 'down' })
    const wrapper = await render()
    expect(wrapper.get('[role="alert"]').text()).toBe('down')
  })
})
