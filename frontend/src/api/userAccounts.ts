import { apiClient } from './client'

export interface UserAccount {
  id: number
  name: string
  platform: string
  type: string
  status: string
  paused: boolean
  error_message: string
  concurrency: number
  gateway_id: number
  gateway_name: string
  requests_24h: number
  created_at: string
  last_used_at: string | null
}

export interface UserAccountList {
  items: UserAccount[]
  disclosure_version: string
}

export interface ClaudeSignIn {
  auth_url: string
  session_id: string
}

export interface ClaudeFinish {
  session_id: string
  code: string
  name: string
  concurrency: number
  disclosure_version: string
}

export const userAccountsAPI = {
  async list(): Promise<UserAccountList> {
    const { data } = await apiClient.get<UserAccountList>('/user/accounts')
    return data
  },
  async startClaude(gatewayId: number): Promise<ClaudeSignIn> {
    const { data } = await apiClient.post<ClaudeSignIn>('/user/accounts/claude/start', { gateway_id: gatewayId })
    return data
  },
  async finishClaude(input: ClaudeFinish): Promise<UserAccount> {
    const { data } = await apiClient.post<UserAccount>('/user/accounts/claude/finish', input)
    return data
  },
  async update(id: number, input: { name?: string; concurrency?: number; paused?: boolean; gateway_id?: number }): Promise<UserAccount> {
    const { data } = await apiClient.put<UserAccount>(`/user/accounts/${id}`, input)
    return data
  },
  async remove(id: number): Promise<void> {
    await apiClient.delete(`/user/accounts/${id}`)
  }
}
