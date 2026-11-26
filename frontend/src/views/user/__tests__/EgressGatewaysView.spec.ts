import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import EgressGatewaysView from '../EgressGatewaysView.vue'
import type { EgressGateway } from '@/api/egressGateways'

const { list, createEnrollment, update, measure, revoke, copyToClipboard, showSuccess, showError } = vi.hoisted(() => ({
  list: vi.fn(), createEnrollment: vi.fn(), update: vi.fn(), measure: vi.fn(), revoke: vi.fn(),
  copyToClipboard: vi.fn(), showSuccess: vi.fn(), showError: vi.fn()
}))
vi.mock('@/api/egressGateways', () => ({ egressGatewaysAPI: { list, createEnrollment, update, measure, revoke } }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess, showError }) }))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard }) }))
vi.mock('@/utils/format', () => ({ formatDateTime: (value: string) => value }))
vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { template: '<main><slot /></main>' } }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string, args?: Record<string, unknown>) => args ? `${key} ${JSON.stringify(args)}` : key }) }))

const gateway = (over: Partial<EgressGateway> = {}): EgressGateway => ({
  id: 1, name: 'Mac', device_id: 'gw-1', connected: true, streams: 2, exit_ip: '203.0.113.9', version: '1', capacity: 100,
  capacity_limit: null, effective_capacity: 100, measured_mbps: 52.4, measured_at: '2026-11-25T00:00:00Z', accounts: 0,
  used_concurrency: 0, created_at: '2026-11-25T00:00:00Z', last_seen_at: '2026-11-25T00:00:00Z', ...over
})
const answer = (...items: EgressGateway[]) => ({ items, max: 3, image: 'example/egress:1' })
const mounted: ReturnType<typeof mount>[] = []
async function render() {
  const wrapper = mount(EgressGatewaysView, {
    global: { stubs: { BaseDialog: { props: ['show', 'title'], emits: ['close'], template: '<section v-if="show" role="dialog"><slot /><slot name="footer" /></section>' } } }
  })
  mounted.push(wrapper)
  await flushPromises()
  return wrapper
}
beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  vi.clearAllMocks()
  list.mockResolvedValue(answer(gateway()))
})
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount())
  vi.useRealTimers()
})

describe('egress gateways', () => {
  it('lists gateways without secrets', async () => {
    const wrapper = await render()
    expect(wrapper.text()).toContain('203.0.113.9')
    expect(wrapper.text()).toContain('egressGateways.online')
    expect(wrapper.text()).toContain('"value":"52"')
  })

  it('shows a command, notices the new gateway, and forgets the token', async () => {
    createEnrollment.mockResolvedValue({ token: 'egt_abcdef123', expires_at: 'soon' })
    const wrapper = await render()
    await wrapper.get('[data-testid="add"]').trigger('click')
    await wrapper.get('#gateway-name').setValue(' Office ')
    await wrapper.get('[data-testid="create"]').trigger('click')
    await flushPromises()
    expect(createEnrollment).toHaveBeenCalledWith('Office')
    const command = wrapper.get('[data-testid="command"]').text()
    expect(command).toContain(`EGRESS_HUB_URL=${window.location.origin}`)
    expect(command).toContain('EGRESS_JOIN_TOKEN=egt_abcdef123')
    expect(command).toContain('-v sub2-egress-abcdef:/var/lib/egress-gateway')
    expect(command).toContain('example/egress:1')
    await wrapper.get('[data-testid="copy"]').trigger('click')
    expect(copyToClipboard.mock.calls[0][0]).toContain('egt_abcdef123')

    expect(wrapper.text()).toContain('egressGateways.waiting')
    list.mockResolvedValue(answer(gateway(), gateway({ id: 2, name: 'Office' })))
    await vi.advanceTimersByTimeAsync(3000)
    await flushPromises()
    expect(wrapper.text()).toContain('egressGateways.connected {"name":"Office"}')
    await wrapper.get('[data-testid="done"]').trigger('click')
    await flushPromises()
    expect(wrapper.html()).not.toContain('egt_abcdef123')
  })

  it('does not poll unless a gateway is being added', async () => {
    await render()
    await vi.advanceTimersByTimeAsync(30000)
    expect(list).toHaveBeenCalledTimes(1)
  })

  it('stops adding at the limit', async () => {
    list.mockResolvedValue(answer(gateway(), gateway({ id: 2 }), gateway({ id: 3 })))
    const wrapper = await render()
    expect(wrapper.get('[data-testid="add"]').attributes('disabled')).toBeDefined()
    expect(wrapper.text()).toContain('egressGateways.limitReached')
  })

  it('validates and saves the limit', async () => {
    update.mockResolvedValue(gateway({ name: 'New', capacity_limit: 20, effective_capacity: 20 }))
    const wrapper = await render()
    await wrapper.get('[data-testid="edit"]').trigger('click')
    for (const bad of ['0', '513', '1.5', 'abc', '-1']) {
      await wrapper.get('#edit-limit').setValue(bad)
      await wrapper.get('[data-testid="save"]').trigger('click')
      expect(wrapper.text()).toContain('egressGateways.limitInvalid')
    }
    expect(update).not.toHaveBeenCalled()
    await wrapper.get('#edit-name').setValue('New')
    await wrapper.get('#edit-limit').setValue('20')
    await wrapper.get('[data-testid="save"]').trigger('click')
    await flushPromises()
    expect(update).toHaveBeenCalledWith(1, { name: 'New', capacity_limit: 20 })
    expect(wrapper.text()).toContain('"capacity":20')
    await wrapper.get('[data-testid="edit"]').trigger('click')
    await wrapper.get('#edit-limit').setValue('')
    await wrapper.get('[data-testid="save"]').trigger('click')
    await flushPromises()
    expect(update).toHaveBeenLastCalledWith(1, { name: 'New', capacity_limit: null })
  })

  it('warns about linked accounts before removing', async () => {
    list.mockResolvedValue(answer(gateway({ accounts: 4 })))
    const wrapper = await render()
    await wrapper.get('[data-testid="remove"]').trigger('click')
    expect(wrapper.text()).toContain('egressGateways.removeAccounts {"count":4}')
    revoke.mockRejectedValueOnce({ message: 'nope' })
    await wrapper.get('[data-testid="confirm-remove"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('nope')
    revoke.mockResolvedValueOnce(undefined)
    await wrapper.get('[data-testid="confirm-remove"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-gateway-id="1"]').exists()).toBe(false)
  })

  it('measures online gateways only', async () => {
    list.mockResolvedValue(answer(gateway(), gateway({ id: 2, connected: false, last_seen_at: null })))
    measure.mockResolvedValueOnce(gateway({ measured_mbps: 80 })).mockRejectedValueOnce({ message: 'busy' })
    const wrapper = await render()
    const buttons = wrapper.findAll('[data-testid="measure"]')
    expect(buttons[1].attributes('disabled')).toBeDefined()
    expect(wrapper.text()).toContain('egressGateways.neverSeen')
    await buttons[0].trigger('click')
    await flushPromises()
    expect(showSuccess).toHaveBeenCalledWith('egressGateways.measured {"value":"80"}')
    await buttons[0].trigger('click')
    await flushPromises()
    expect(showError).toHaveBeenCalledWith('busy')
  })

  it('reports a failed load and recovers', async () => {
    list.mockRejectedValueOnce({ message: 'down' })
    const wrapper = await render()
    expect(wrapper.get('[role="alert"]').text()).toBe('down')
    await wrapper.get('[data-testid="refresh"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('203.0.113.9')
  })
})
