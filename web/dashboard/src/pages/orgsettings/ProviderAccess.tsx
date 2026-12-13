import { ProviderKeysSection as ProviderCredentials } from './ProviderKeysSection'
import { VerifiedChatSection } from './VerifiedChatSection'

export function ProviderKeysSection({ org }: { org: string }) {
  // The password fields and pending confirmations belong to a single org.
  return (
    <div key={org} className="space-y-6">
      <VerifiedChatSection org={org} />
      <ProviderCredentials org={org} />
    </div>
  )
}
