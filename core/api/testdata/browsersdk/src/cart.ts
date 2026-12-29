export interface Item { name: string; price?: { amount: number } }

export function totalOf(items: Item[]): number {
  let sum = 0
  for (const item of items) {
    sum += item.price!.amount // the one that has no price throws
  }
  return sum
}
