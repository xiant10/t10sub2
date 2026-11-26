<template>
  <AppLayout>
    <div class="mx-auto max-w-5xl space-y-6">
      <section class="card" aria-labelledby="accounts-title">
        <div class="flex flex-wrap items-start justify-between gap-4 border-b border-gray-100 p-5 dark:border-dark-700 sm:p-6">
          <div class="max-w-xl">
            <h2 id="accounts-title" class="text-lg font-semibold text-gray-900 dark:text-white">{{ t('userAccounts.title') }}</h2>
            <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('userAccounts.description') }}</p>
          </div>
          <div class="flex gap-2">
            <button type="button" class="btn btn-secondary" data-testid="refresh" :disabled="loading" @click="load">{{ t('common.refresh') }}</button>
            <button type="button" class="btn btn-primary" data-testid="add" :disabled="!loaded || online.length === 0" @click="openAdd">{{ t('userAccounts.add') }}</button>
          </div>
        </div>
        <div class="p-5 sm:p-6" :aria-busy="loading">
          <p v-if="loadError" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ loadError }}</p>
          <p v-else-if="!loaded" role="status" class="py-8 text-center text-sm text-gray-500 dark:text-gray-400">{{ t('userAccounts.loading') }}</p>
          <template v-else>
            <p v-if="online.length === 0" class="mb-5 text-sm text-amber-700 dark:text-amber-400">
              {{ t('userAccounts.needGateway') }}
              <router-link to="/gateways" class="underline">{{ t('userAccounts.goToGateways') }}</router-link>
            </p>
            <p v-if="accounts.length === 0" class="rounded-xl border border-dashed border-gray-200 px-4 py-10 text-center text-sm text-gray-500 dark:border-dark-700 dark:text-gray-400">{{ t('userAccounts.empty') }}</p>
            <ul v-else class="divide-y divide-gray-100 dark:divide-dark-700">
              <li v-for="account in accounts" :key="account.id" class="space-y-4 py-5 first:pt-0 last:pb-0" :data-account-id="account.id">
                <div class="flex flex-wrap items-start justify-between gap-3">
                  <div class="min-w-0">
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="break-all font-medium text-gray-900 dark:text-white">{{ account.name }}</span>
                      <span class="rounded-md px-2 py-0.5 text-xs" :class="state(account).style">{{ state(account).label }}</span>
                    </div>
                    <p v-if="account.error_message" class="mt-1 break-words text-xs text-red-600 dark:text-red-400">{{ account.error_message }}</p>
                  </div>
                  <div class="flex flex-wrap gap-2">
                    <button type="button" class="btn btn-secondary btn-sm" data-testid="pause" :disabled="busy" @click="togglePause(account)">{{ account.paused ? t('userAccounts.resume') : t('userAccounts.pause') }}</button>
                    <button type="button" class="btn btn-ghost btn-sm text-red-600 hover:bg-red-50 dark:text-red-400 dark:hover:bg-red-950/20" data-testid="remove" :disabled="busy" :aria-label="`${t('userAccounts.remove')} ${account.name}`" @click="openRemove(account)">{{ t('userAccounts.remove') }}</button>
                  </div>
                </div>
                <dl class="grid grid-cols-2 gap-4 text-sm sm:grid-cols-4">
                  <div v-for="fact in facts(account)" :key="fact.label" class="min-w-0">
                    <dt class="text-xs text-gray-500 dark:text-gray-400">{{ fact.label }}</dt>
                    <dd class="mt-0.5 break-all text-gray-900 dark:text-white">{{ fact.value }}</dd>
                  </div>
                </dl>
              </li>
            </ul>
            <p v-if="accounts.length > 0" class="mt-5 text-sm text-gray-500 dark:text-gray-400">{{ t('userAccounts.useHint') }}</p>
          </template>
        </div>
      </section>
    </div>

    <BaseDialog :show="adding" :title="t('userAccounts.addTitle')" :close-on-escape="!busy" @close="closeAdd">
      <div v-if="!signIn" class="space-y-4">
        <p class="font-medium text-gray-900 dark:text-white">{{ t('userAccounts.noticeTitle') }}</p>
        <ul class="list-disc space-y-2 pl-5 text-sm text-gray-600 dark:text-gray-300">
          <li>{{ t('userAccounts.notice1') }}</li>
          <li>{{ t('userAccounts.notice2') }}</li>
          <li>{{ t('userAccounts.notice3') }}</li>
        </ul>
        <div>
          <label for="account-gateway" class="input-label">{{ t('userAccounts.gateway') }}</label>
          <select id="account-gateway" v-model="gatewayId" class="input">
            <option v-for="gateway in online" :key="gateway.id" :value="gateway.id">{{ gateway.name }}{{ gateway.exit_ip ? ` (${gateway.exit_ip})` : '' }}</option>
          </select>
        </div>
        <label class="flex items-start gap-2 text-sm text-gray-700 dark:text-gray-200">
          <input v-model="accepted" data-testid="accept" type="checkbox" class="mt-0.5" />
          <span>{{ t('userAccounts.accept') }}</span>
        </label>
      </div>
      <div v-else class="space-y-4">
        <div>
          <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('userAccounts.step1') }}</p>
          <a :href="signIn.auth_url" target="_blank" rel="noopener noreferrer" data-testid="sign-in" class="btn btn-secondary mt-2 inline-flex">{{ t('userAccounts.openSignIn') }}</a>
        </div>
        <div>
          <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('userAccounts.step2') }}</p>
          <label for="account-code" class="sr-only">{{ t('userAccounts.code') }}</label>
          <input id="account-code" v-model="code" class="input mt-2 font-mono" autocomplete="off" spellcheck="false" :placeholder="t('userAccounts.code')" />
        </div>
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label for="account-name" class="input-label">{{ t('userAccounts.name') }}</label>
            <input id="account-name" v-model="name" class="input" maxlength="64" :placeholder="t('userAccounts.namePlaceholder')" />
          </div>
          <div>
            <label for="account-concurrency" class="input-label">{{ t('userAccounts.concurrency') }}</label>
            <input id="account-concurrency" v-model="concurrency" class="input" inputmode="numeric" />
          </div>
        </div>
      </div>
      <p v-if="dialogError" role="alert" class="mt-3 text-sm text-red-600 dark:text-red-400">{{ dialogError }}</p>
      <template #footer>
        <div class="flex justify-end gap-3">
          <button type="button" class="btn btn-secondary" :disabled="busy" @click="closeAdd">{{ t('common.cancel') }}</button>
          <button v-if="!signIn" type="button" class="btn btn-primary" data-testid="start" :disabled="busy || !accepted || !gatewayId" @click="start">{{ busy ? t('userAccounts.starting') : t('userAccounts.start') }}</button>
          <button v-else type="button" class="btn btn-primary" data-testid="finish" :disabled="busy || !code.trim() || !name.trim()" @click="finish">{{ busy ? t('userAccounts.finishing') : t('userAccounts.finish') }}</button>
        </div>
      </template>
    </BaseDialog>

    <BaseDialog :show="!!removeTarget" :title="t('userAccounts.removeTitle')" width="narrow" :close-on-escape="!busy" @close="closeRemove">
      <p class="text-sm text-gray-600 dark:text-gray-300">{{ t('userAccounts.removeConfirm', { name: removeTarget?.name ?? '' }) }}</p>
      <p v-if="dialogError" role="alert" class="mt-3 text-sm text-red-600 dark:text-red-400">{{ dialogError }}</p>
      <template #footer>
        <div class="flex justify-end gap-3">
          <button type="button" class="btn btn-secondary" :disabled="busy" @click="closeRemove">{{ t('common.cancel') }}</button>
          <button type="button" class="btn btn-danger" data-testid="confirm-remove" :disabled="busy" @click="confirmRemove">{{ busy ? t('common.processing') : t('userAccounts.remove') }}</button>
        </div>
      </template>
    </BaseDialog>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { egressGatewaysAPI, type EgressGateway } from '@/api/egressGateways'
import { userAccountsAPI, type ClaudeSignIn, type UserAccount } from '@/api/userAccounts'
import BaseDialog from '@/components/common/BaseDialog.vue'
import AppLayout from '@/components/layout/AppLayout.vue'
import { useAppStore } from '@/stores/app'
import { formatDateTime } from '@/utils/format'

const { t } = useI18n()
const appStore = useAppStore()
const accounts = ref<UserAccount[]>([])
const gateways = ref<EgressGateway[]>([])
const disclosure = ref('')
const loaded = ref(false)
const loading = ref(false)
const loadError = ref('')
const busy = ref(false)
const dialogError = ref('')

const adding = ref(false)
const accepted = ref(false)
const gatewayId = ref<number | null>(null)
const signIn = ref<ClaudeSignIn | null>(null)
const code = ref('')
const name = ref('')
const concurrency = ref('3')
const removeTarget = ref<UserAccount | null>(null)
let unmounted = false

const online = computed(() => gateways.value.filter(gateway => gateway.connected))

function errorMessage(error: unknown, fallback: string): string {
  const message = (error as { message?: unknown } | null)?.message
  return typeof message === 'string' && message ? message : fallback
}

function state(account: UserAccount): { label: string; style: string } {
  const gray = 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-gray-300'
  const amber = 'bg-amber-50 text-amber-700 dark:bg-amber-900/20 dark:text-amber-300'
  if (!account.gateway_name) return { label: t('userAccounts.noGateway'), style: amber }
  if (account.status !== 'active') return { label: t('userAccounts.error'), style: amber }
  if (account.paused) return { label: t('userAccounts.paused'), style: gray }
  return { label: t('userAccounts.active'), style: 'bg-emerald-50 text-emerald-700 dark:bg-emerald-900/20 dark:text-emerald-300' }
}

function facts(account: UserAccount): { label: string; value: string }[] {
  return [
    { label: t('userAccounts.gateway'), value: account.gateway_name || '—' },
    { label: t('userAccounts.concurrency'), value: String(account.concurrency) },
    { label: t('userAccounts.requests'), value: String(account.requests_24h) },
    { label: t('userAccounts.lastUsed'), value: account.last_used_at ? formatDateTime(account.last_used_at) : t('userAccounts.never') }
  ]
}

async function load(): Promise<void> {
  if (loading.value) return
  loading.value = true
  loadError.value = ''
  try {
    const [own, mine] = await Promise.all([userAccountsAPI.list(), egressGatewaysAPI.list()])
    if (unmounted) return
    accounts.value = own.items
    disclosure.value = own.disclosure_version
    gateways.value = mine.items
    loaded.value = true
  } catch (error) {
    if (!unmounted) loadError.value = errorMessage(error, t('userAccounts.loadFailed'))
  } finally {
    loading.value = false
  }
}

function openAdd(): void {
  accepted.value = false
  signIn.value = null
  code.value = ''
  name.value = ''
  concurrency.value = '3'
  gatewayId.value = online.value[0]?.id ?? null
  dialogError.value = ''
  adding.value = true
}

function closeAdd(): void {
  if (busy.value) return
  adding.value = false
  signIn.value = null
  code.value = ''
  dialogError.value = ''
}

async function start(): Promise<void> {
  if (busy.value || !accepted.value || !gatewayId.value) return
  busy.value = true
  dialogError.value = ''
  try {
    const result = await userAccountsAPI.startClaude(gatewayId.value)
    if (!unmounted) signIn.value = result
  } catch (error) {
    if (!unmounted) dialogError.value = errorMessage(error, t('userAccounts.actionFailed'))
  } finally {
    busy.value = false
  }
}

async function finish(): Promise<void> {
  if (busy.value || !signIn.value) return
  const text = concurrency.value.trim()
  const slots = Number(text)
  if (!/^\d+$/.test(text) || slots < 1 || slots > 100) {
    dialogError.value = t('userAccounts.concurrencyInvalid')
    return
  }
  busy.value = true
  dialogError.value = ''
  try {
    const account = await userAccountsAPI.finishClaude({
      session_id: signIn.value.session_id, code: code.value.trim(), name: name.value.trim(), concurrency: slots, disclosure_version: disclosure.value
    })
    if (unmounted) return
    accounts.value = [...accounts.value, account]
    adding.value = false
    signIn.value = null
    code.value = ''
    appStore.showSuccess(t('userAccounts.added'))
  } catch (error) {
    if (!unmounted) dialogError.value = errorMessage(error, t('userAccounts.actionFailed'))
  } finally {
    busy.value = false
  }
}

async function togglePause(account: UserAccount): Promise<void> {
  if (busy.value) return
  busy.value = true
  try {
    const updated = await userAccountsAPI.update(account.id, { paused: !account.paused })
    if (!unmounted) accounts.value = accounts.value.map(item => item.id === updated.id ? updated : item)
  } catch (error) {
    if (!unmounted) appStore.showError(errorMessage(error, t('userAccounts.actionFailed')))
  } finally {
    busy.value = false
  }
}

function openRemove(account: UserAccount): void {
  removeTarget.value = account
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
    await userAccountsAPI.remove(id)
    if (unmounted) return
    accounts.value = accounts.value.filter(account => account.id !== id)
    removeTarget.value = null
    appStore.showSuccess(t('userAccounts.removed'))
  } catch (error) {
    if (!unmounted) dialogError.value = errorMessage(error, t('userAccounts.actionFailed'))
  } finally {
    busy.value = false
  }
}

onMounted(() => { void load() })
onBeforeUnmount(() => { unmounted = true })
</script>
