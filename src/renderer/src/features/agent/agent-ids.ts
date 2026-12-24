let entrySeq = 0

export function nextEntryId(): string {
  entrySeq += 1
  return `a${entrySeq}`
}

let tokenSeq = 0

export function nextRunToken(): number {
  tokenSeq += 1
  return tokenSeq
}
