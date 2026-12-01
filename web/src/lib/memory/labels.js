// the label of a bank as used in specs and selectors: "user" or "kind:name"
export const labelOf = (banks, id) => { const b = banks.find((x) => x.id === id); return b ? (b.kind === 'user' ? 'user' : `${b.kind}:${b.name}`) : ''; };
