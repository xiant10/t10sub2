<template>
  <AppLayout>
    <div class="mx-auto max-w-5xl space-y-6">
      <section class="card" aria-labelledby="gateways-title">
        <div class="flex flex-wrap items-start justify-between gap-4 border-b border-gray-100 p-5 dark:border-dark-700 sm:p-6">
          <div class="max-w-xl">
            <h2 id="gateways-title" class="text-lg font-semibold text-gray-900 dark:text-white">{{ t('egressGateways.title') }}</h2>
            <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('egressGateways.description') }}</p>
          </div>
          <div class="flex gap-2">
            <button type="button" class="btn btn-secondary" data-testid="refresh" :disabled="loading" @click="load()">{{ t('common.refresh') }}</button>
            <button type="button" class="btn btn-primary" data-testid="add" :disabled="!loaded || atLimit" @click="openAdd">{{ t('egressGateways.add') }}</button>
          </div>
        </div>
        <div class="p-5 sm:p-6" :aria-busy="loading">
          <p v-if="loadError" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ loadError }}</p>
          <p v-else-if="!loaded" role="status" class="py-8 text-center text-sm text-gray-500 dark:text-gray-400">{{ t('egressGateways.loading') }}</p>
          <p v-else-if="gateways.length === 0" class="rounded-xl border border-dashed border-gray-200 px-4 py-10 text-center text-sm text-gray-500 dark:border-dark-700 dark:text-gray-400">{{ t('egressGateways.empty') }}</p>
          <ul v-else class="divide-y divide-gray-100 dark:divide-dark-700">
            <li v-for="gateway in gateways" :key="gateway.id" class="space-y-4 py-5 first:pt-0 last:pb-0" :data-gateway-id="gateway.id">
              <div class="flex flex-wrap items-start justify-between gap-3">
                <div class="min-w-0">
                  <div class="flex flex-wrap items-center gap-2">
                    <span class="break-all font-medium text-gray-900 dark:text-white">{{ gateway.name }}</span>
                    <span
                      class="rounded-md px-2 py-0.5 text-xs"
                      :class="gateway.connected ? 'bg-emerald-50 text-emerald-700 dark:bg-emerald-900/20 dark:text-emerald-300' : 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-gray-300'"
                    >{{ gateway.connected ? t('egressGateways.online') : t('egressGateways.offline') }}</span>
                  </div>
                  <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ activity(gateway) }}</p>
                </div>
                <div class="flex flex-wrap gap-2">
                  <button type="button" class="btn btn-secondary btn-sm" data-testid="measure" :disabled="!gateway.connected || measuring !== null" @click="measure(gateway)">{{ measuring === gateway.id ? t('egressGateways.measuring') : t('egressGateways.measure') }}</button>
                  <button type="button" class="btn btn-secondary btn-sm" data-testid="edit" :aria-label="`${t('egressGateways.edit')} ${gateway.name}`" @click="openEdit(gateway)">{{ t('egressGateways.edit') }}</button>
                  <button type="button" class="btn btn-ghost btn-sm text-red-600 hover:bg-red-50 dark:text-red-400 dark:hover:bg-red-950/20" data-testid="remove" :aria-label="`${t('egressGateways.remove')} ${gateway.name}`" @click="openRemove(gateway)">{{ t('egressGateways.remove') }}</button>
                </div>
              </div>
              <dl class="grid grid-cols-2 gap-4 text-sm sm:grid-cols-5">
                <div v-for="fact in facts(gateway)" :key="fact.label" class="min-w-0">
                  <dt class="text-xs text-gray-500 dark:text-gray-400">{{ fact.label }}</dt>
                  <dd class="mt-0.5 break-all text-gray-900 dark:text-white">{{ fact.value }}</dd>
                </div>
              </dl>
            </li>
          </ul>
          <p v-if="loaded && atLimit" class="mt-5 text-sm text-gray-500 dark:text-gray-400">{{ t('egressGateways.limitReached', { max }) }}</p>
        </div>
      </section>
    </div>

    <BaseDialog :show="adding" :title="t('egressGateways.addTitle')" :close-on-escape="!busy" @close="closeAdd">
      <div v-if="!enrollment" class="space-y-4">
        <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('egressGateways.addIntro') }}</p>
        <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('egressGateways.addTrust') }}</p>
        <div>
          <label for="gateway-name" class="input-label">{{ t('egressGateways.name') }}</label>
          <input id="gateway-name" v-model="newName" class="input" maxlength="64" :placeholder="t('egressGateways.namePlaceholder')" @keydown.enter.prevent="createCommand" />
        </div>
      </div>
      <div v-else class="space-y-4">
        <div>
          <p class="input-label">{{ t('egressGateways.commandTitle') }}</p>
          <pre data-testid="command" class="max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-xl bg-gray-50 p-4 font-mono text-xs text-gray-800 dark:bg-dark-800 dark:text-gray-200">{{ command }}</pre>
        </div>
        <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('egressGateways.commandExpires', { time: formatDateTime(enrollment.expires_at) }) }}</p>
        <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('egressGateways.keepVolume', { volume }) }}</p>
        <p role="status" class="text-sm" :class="joined ? 'text-emerald-600 dark:text-emerald-400' : 'text-gray-500 dark:text-gray-400'">{{ joined ? t('egressGateways.connected', { name: joined.name }) : t('egressGateways.waiting') }}</p>
      </div>
      <p v-if="dialogError" role="alert" class="mt-3 text-sm text-red-600 dark:text-red-400">{{ dialogError }}</p>
      <template #footer>
        <div class="flex justify-end gap-3">
          <template v-if="!enrollment">
            <button type="button" class="btn btn-secondary" :disabled="busy" @click="closeAdd">{{ t('common.cancel') }}</button>
            <button type="button" class="btn btn-primary" data-testid="create" :disabled="busy || !newName.trim()" @click="createCommand">{{ busy ? t('egressGateways.creating') : t('egressGateways.create') }}</button>
          </template>
          <template v-else>
            <button type="button" class="btn btn-secondary" data-testid="copy" @click="copyToClipboard(command)">{{ t('egressGateways.copy') }}</button>
            <button type="button" class="btn btn-primary" data-testid="done" @click="closeAdd">{{ t('egressGateways.done') }}</button>
          </template>
        </div>
      </template>
    </BaseDialog>

    <BaseDialog :show="!!editTarget" :title="t('egressGateways.editTitle')" width="narrow" :close-on-escape="!busy" @close="closeEdit">
      <div class="space-y-4">
        <div>
          <label for="edit-name" class="input-label">{{ t('egressGateways.name') }}</label>
          <input id="edit-name" v-model="editName" class="input" maxlength="64" />
        </div>
        <div>
          <label for="edit-limit" class="input-label">{{ t('egressGateways.limit') }}</label>
          <input id="edit-limit" v-model="editLimit" class="input" inputmode="numeric" />
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('egressGateways.limitHint', { capacity: editTarget?.capacity ?? 0 }) }}</p>
        </div>
      </div>
      <p v-if="dialogError" role="alert" class="mt-3 text-sm text-red-600 dark:text-red-400">{{ dialogError }}</p>
      <template #footer>
        <div class="flex justify-end gap-3">
          <button type="button" class="btn btn-secondary" :disabled="busy" @click="closeEdit">{{ t('common.cancel') }}</button>
          <button type="button" class="btn btn-primary" data-testid="save" :disabled="busy || !editName.trim()" @click="saveEdit">{{ busy ? t('common.processing') : t('common.save') }}</button>
        </div>
      </template>
    </BaseDialog>

    <BaseDialog :show="!!removeTarget" :title="t('egressGateways.removeTitle')" width="narrow" :close-on-escape="!busy" @close="closeRemove">
      <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('egressGateways.removeConfirm', { name: removeTarget?.name ?? '' }) }}</p>
      <p v-if="removeTarget && removeTarget.accounts > 0" class="mt-3 text-sm text-amber-700 dark:text-amber-400">{{ t('egressGateways.removeAccounts', { count: removeTarget.accounts }) }}</p>
      <p v-if="dialogError" role="alert" class="mt-3 text-sm text-red-600 dark:text-red-400">{{ dialogError }}</p>
      <template #footer>
        <div class="flex justify-end gap-3">
          <button type="button" class="btn btn-secondary" :disabled="busy" @click="closeRemove">{{ t('common.cancel') }}</button>
          <button type="button" class="btn btn-danger" data-testid="confirm-remove" :disabled="busy" @click="confirmRemove">{{ busy ? t('common.processing') : t('egressGateways.remove') }}</button>
        </div>
      </template>
    </BaseDialog>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { egressGatewaysAPI, type EgressEnrollment, type EgressGateway } from '@/api/egressGateways'
import BaseDialog from '@/components/common/BaseDialog.vue'
import AppLayout from '@/components/layout/AppLayout.vue'
import { useClipboard } from '@/composables/useClipboard'
import { useAppStore } from '@/stores/app'
import { formatDateTime } from '@/utils/format'

const POLL_MS = 3000

const { t } = useI18n()
const appStore = useAppStore()
const { copyToClipboard } = useClipboard()

const gateways = ref<EgressGateway[]>([])
const max = ref(0)
const image = ref('')
const loaded = ref(false)
const loading = ref(false)
const loadError = ref('')
const measuring = ref<number | null>(null)
const busy = ref(false)
const dialogError = ref('')

const adding = ref(false)
const newName = ref('')
const enrollment = ref<EgressEnrollment | null>(null)
const joined = ref<EgressGateway | null>(null)
let knownIds = new Set<number>()
const volume = ref('')

const editTarget = ref<EgressGateway | null>(null)
const editName = ref('')
const editLimit = ref('')
const removeTarget = ref<EgressGateway | null>(null)

let timer: ReturnType<typeof setInterval> | undefined
let unmounted = false

const atLimit = computed(() => gateways.value.length >= max.value)

// One volume and container per gateway: each has its own key.
const command = computed(() => enrollment.value === null ? '' : [
  `docker run -d --name ${volume.value} --restart unless-stopped --stop-timeout 70`,
  `-v ${volume.value}:/var/lib/egress-gateway`,
  `-e EGRESS_HUB_URL=${window.location.origin}`,
  `-e EGRESS_JOIN_TOKEN=${enrollment.value.token}`,
  image.value
].join(' \\\n  '))

function errorMessage(error: unknown, fallback: string): string {
  const message = (error as { message?: unknown } | null)?.message
  return typeof message === 'string' && message ? message : fallback
}

function mbps(gateway: EgressGateway): string {
  return gateway.measured_mbps === null ? '' : String(Math.round(gateway.measured_mbps))
}

function activity(gateway: EgressGateway): string {
  if (gateway.connected) return t('egressGateways.streams', { count: gateway.streams })
  return gateway.last_seen_at ? t('egressGateways.lastSeen', { date: formatDateTime(gateway.last_seen_at) }) : t('egressGateways.neverSeen')
}

function facts(gateway: EgressGateway): { label: string; value: string }[] {
  return [
    { label: t('egressGateways.exitIp'), value: gateway.exit_ip || t('egressGateways.unknown') },
    { label: t('egressGateways.upload'), value: gateway.measured_mbps === null ? t('egressGateways.notMeasured') : t('egressGateways.mbps', { value: mbps(gateway) }) },
    { label: t('egressGateways.capacity'), value: t('egressGateways.capacityValue', { used: gateway.used_concurrency, capacity: gateway.effective_capacity }) },
    { label: t('egressGateways.accounts'), value: String(gateway.accounts) },
    { label: t('egressGateways.version'), value: gateway.version || t('egressGateways.unknown') }
  ]
}

function replace(updated: EgressGateway): void {
  gateways.value = gateways.value.map(gateway => gateway.id === updated.id ? updated : gateway)
}

// A silent load keeps the list on screen when a poll fails.
async function load(silent = false): Promise<void> {
  if (loading.value) return
  loading.value = true
  if (!silent) loadError.value = ''
  try {
    const result = await egressGatewaysAPI.list()
    if (unmounted) return
    gateways.value = result.items
    max.value = result.max
    image.value = result.image
    loaded.value = true
    loadError.value = ''
    if (enrollment.value) joined.value = result.items.find(gateway => gateway.connected && !knownIds.has(gateway.id)) ?? joined.value
  } catch (error) {
    if (!unmounted && !silent) loadError.value = errorMessage(error, t('egressGateways.loadFailed'))
  } finally {
    loading.value = false
  }
}

function openAdd(): void {
  newName.value = ''
  enrollment.value = null
  joined.value = null
  dialogError.value = ''
  adding.value = true
}

async function createCommand(): Promise<void> {
  if (busy.value || !newName.value.trim()) return
  busy.value = true
  dialogError.value = ''
  try {
    const result = await egressGatewaysAPI.createEnrollment(newName.value.trim())
    if (unmounted) return
    knownIds = new Set(gateways.value.map(gateway => gateway.id))
    volume.value = `sub2-egress-${result.token.slice(4, 10)}`
    enrollment.value = result
  } catch (error) {
    if (!unmounted) dialogError.value = errorMessage(error, t('egressGateways.createFailed'))
  } finally {
    busy.value = false
  }
}

function closeAdd(): void {
  if (busy.value) return
  adding.value = false
  enrollment.value = null // the token is not kept
  joined.value = null
  dialogError.value = ''
  void load(true)
}

async function measure(gateway: EgressGateway): Promise<void> {
  if (measuring.value !== null) return
  measuring.value = gateway.id
  try {
    const updated = await egressGatewaysAPI.measure(gateway.id)
    if (unmounted) return
    replace(updated)
    appStore.showSuccess(t('egressGateways.measured', { value: mbps(updated) }))
  } catch (error) {
    if (!unmounted) appStore.showError(errorMessage(error, t('egressGateways.measureFailed')))
  } finally {
    measuring.value = null
  }
}

function openEdit(gateway: EgressGateway): void {
  editTarget.value = gateway
  editName.value = gateway.name
  editLimit.value = gateway.capacity_limit === null ? '' : String(gateway.capacity_limit)
  dialogError.value = ''
}

function closeEdit(): void {
  if (busy.value) return
  editTarget.value = null
  dialogError.value = ''
}

async function saveEdit(): Promise<void> {
  if (!editTarget.value || busy.value || !editName.value.trim()) return
  const text = editLimit.value.trim()
  const limit = text === '' ? null : Number(text)
  if (limit !== null && (!/^\d+$/.test(text) || limit < 1 || limit > 512)) {
    dialogError.value = t('egressGateways.limitInvalid')
    return
  }
  busy.value = true
  dialogError.value = ''
  try {
    const updated = await egressGatewaysAPI.update(editTarget.value.id, { name: editName.value.trim(), capacity_limit: limit })
    if (unmounted) return
    replace(updated)
    editTarget.value = null
    appStore.showSuccess(t('egressGateways.saved'))
  } catch (error) {
    if (!unmounted) dialogError.value = errorMessage(error, t('egressGateways.saveFailed'))
  } finally {
    busy.value = false
  }
}

function openRemove(gateway: EgressGateway): void {
  removeTarget.value = gateway
  dialogError.value = ''
}

function closeRemove(): void {
  if (busy.value) return
  removeTarget.value = null
  dialogError.value = ''
}

async function confirmRemove(): Promise<void> {
  if (!removeTarget.value || busy.value) return
  const id = removeTarget.value.id
  busy.value = true
  dialogError.value = ''
  try {
    await egressGatewaysAPI.revoke(id)
    if (unmounted) return
    gateways.value = gateways.value.filter(gateway => gateway.id !== id)
    removeTarget.value = null
    appStore.showSuccess(t('egressGateways.removed'))
  } catch (error) {
    if (!unmounted) dialogError.value = errorMessage(error, t('egressGateways.removeFailed'))
  } finally {
    busy.value = false
  }
}

onMounted(() => {
  void load()
  timer = setInterval(() => {
    if (enrollment.value && !joined.value && !document.hidden) void load(true)
  }, POLL_MS)
})
onBeforeUnmount(() => {
  unmounted = true
  clearInterval(timer)
})
</script>
