import { apiRequest } from './api'

// Mirrors MemberView in internal/dashmembers/handler.go.
export interface MemberView {
  user_id: string
  email: string
  role: string
  joined_at: string
}

export interface MembersListResp {
  members: MemberView[]
}

export const membersApi = {
  list: () => apiRequest<MembersListResp>('GET', '/members/'),

  removeMember: (userID: string) =>
    apiRequest<void>('DELETE', `/members/${userID}`),
}
