import { brand } from '../brand'
import { en, type Key, type Message } from './dictionary'

export type { Key } from './dictionary'
type Vars = Record<string, string | number>

const plural = new Intl.PluralRules('en')

/** The text for key: the plural form for vars.n, with `{name}` placeholders filled from vars (`{product}` is the product's name). */
export function t(key: Key, vars?: Vars): string {
  const msg: Message = en[key]
  const text = typeof msg === 'string' ? msg : plural.select(Number(vars?.n ?? 0)) === 'one' ? msg.one : msg.other
  const all: Vars = { product: brand.name, ...vars }
  return text.replace(/\{(\w+)\}/g, (m, k: string) => (k in all ? String(all[k]) : m))
}
