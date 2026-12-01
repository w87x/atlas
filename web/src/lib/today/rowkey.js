// a clickable row is also reachable and operable from the keyboard (not when the key was meant for a button inside it)
export const rowKey = (e) => { if ((e.key === 'Enter' || e.key === ' ') && e.target === e.currentTarget) { e.preventDefault(); e.currentTarget.click(); } };
