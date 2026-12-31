/** Runs fn over items, each with its index, with at most n in flight; the first error stops it. */
export async function pool<T>(items: T[], n: number, fn: (t: T, i: number) => Promise<void>): Promise<void> {
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const i = next++;
      await fn(items[i], i);
    }
  };
  await Promise.all(Array.from({ length: Math.min(n, items.length) }, worker));
}

/**
 * What list gives for each item, in the order of the items. Most documents have
 * no subcollections, so nothing is kept for those that give nothing.
 */
export async function gather(items: string[], n: number, list: (item: string) => Promise<string[]>): Promise<string[]> {
  const found: { i: number; got: string[] }[] = [];
  await pool(items, n, async (item, i) => {
    const got = await list(item);
    if (got.length > 0) found.push({ i, got });
  });
  return found.sort((a, b) => a.i - b.i).flatMap((f) => f.got);
}
