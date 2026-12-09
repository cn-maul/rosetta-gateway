const LABELS: Record<string, string> = {
  'chat': 'Chat',
  'response': 'Response',
  anthropic: 'Anthropic',
  auto: 'Auto',
}

export const PROTOCOL_TONES: Record<string, string> = {
  chat: 'tone-primary',
  response: 'tone-secondary',
  anthropic: 'tone-highlight',
}

export function protocolLabel(protocol: string, empty = '—'): string {
  return LABELS[protocol] ?? (protocol || empty)
}
