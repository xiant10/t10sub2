import { apiClient } from './client'

export interface EgressGateway {
  id: number
  name: string
  device_id: string
  connected: boolean
  streams: number
  exit_ip: string
  version: string
  capacity: number
  capacity_limit: number | null
  effective_capacity: number
  measured_mbps: number | null
  measured_at: string | null
  accounts: number
  used_concurrency: number
  created_at: string
  last_seen_at: string | null
}

export interface EgressGatewayList {
  items: EgressGateway[]
  max: number
  image: string
}

export interface EgressEnrollment {
  token: string
  expires_at: string
}

export const egressGatewaysAPI = {
  async list(): Promise<EgressGatewayList> {
    const { data } = await apiClient.get<EgressGatewayList>('/user/egress-gateways')
    return data
  },
  async createEnrollment(name: string): Promise<EgressEnrollment> {
    const { data } = await apiClient.post<EgressEnrollment>('/user/egress-gateways/enrollments', { name })
    return data
  },
  async update(id: number, input: { name: string; capacity_limit: number | null }): Promise<EgressGateway> {
    const { data } = await apiClient.put<EgressGateway>(`/user/egress-gateways/${id}`, input)
    return data
  },
  async measure(id: number): Promise<EgressGateway> {
    const { data } = await apiClient.post<EgressGateway>(`/user/egress-gateways/${id}/measure`)
    return data
  },
  async revoke(id: number): Promise<void> {
    await apiClient.delete(`/user/egress-gateways/${id}`)
  }
}
