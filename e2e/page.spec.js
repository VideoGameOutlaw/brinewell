import { test, expect } from '@playwright/test';

const open = async (page) => {
  const errors = [];
  page.on('pageerror', (e) => errors.push(e.message));
  page.on('console', (m) => m.type() === 'error' && errors.push(m.text()));
  await page.goto('/');
  await expect(page.locator('html')).toHaveAttribute('data-ready', 'yes', { timeout: 60000 });
  return errors;
};

// ink counts canvas pixels that are not the chart background.
const ink = (page, id) => page.evaluate((i) => {
  const c = document.getElementById(i), d = c.getContext('2d').getImageData(0, 0, c.width, c.height).data;
  let n = 0;
  for (let k = 0; k < d.length; k += 4) if (Math.abs(d[k] - 27) + Math.abs(d[k + 1] - 26) + Math.abs(d[k + 2] - 46) > 60) n++;
  return n;
}, id);

for (const [w, h] of [[375, 812], [1024, 768]]) {
  test(`layout at ${w} pixels with fallback fonts`, async ({ page }) => {
    await page.setViewportSize({ width: w, height: h });
    await page.addInitScript(() => {
      document.addEventListener('DOMContentLoaded', () => {
        const s = document.createElement('style');
        s.textContent = '*{font-family:Verdana !important}';
        document.head.append(s);
      });
    });
    const errors = await open(page);
    await expect(page.getByRole('status').first()).toContainText('series');
    const over = await page.evaluate(() => {
      const bad = [];
      if (document.documentElement.scrollWidth > innerWidth) bad.push('page');
      for (const e of document.querySelectorAll('main *, header *')) {
        const r = e.getBoundingClientRect();
        if (r.width && r.right > innerWidth + 1 && !e.closest('.tablewrap')) bad.push(e.tagName + '#' + e.id);
      }
      return bad;
    });
    expect(over).toEqual([]);
    const clipped = await page.$$eval('button, select', (bs) => bs.filter((b) => b.scrollWidth > b.clientWidth + 1).map((b) => b.textContent));
    expect(clipped).toEqual([]);
    expect(await ink(page, 'chart')).toBeGreaterThan(400);
    expect(await page.getByRole('table', { name: 'Latest values' }).getByRole('row').count()).toBeGreaterThan(1);
    expect(await page.locator('#bits span').count()).toBeGreaterThan(20);
    await page.screenshot({ path: `../web/dist/shot-${w}.png`, fullPage: true });
    expect(errors).toEqual([]);
  });
}

test('queries, errors and examples', async ({ page }) => {
  const errors = await open(page);
  const box = page.getByRole('textbox', { name: 'PromQL expression' });
  await box.fill('sum(rate(requests_total[5m]))');
  await page.getByRole('button', { name: 'Run query' }).click();
  await expect(page.locator('#status')).toHaveText(/^1 series, \d+ points\.$/);
  await box.fill('sum(rate(requests_total[5m])');
  await page.getByRole('button', { name: 'Run query' }).click();
  await expect(page.locator('#status')).toContainText('parse error');
  await page.getByRole('button', { name: 'p90 latency' }).click();
  await expect(page.locator('#status')).toHaveText(/^2 series/);
  await expect(page.getByRole('cell', { name: '{job="api"}' })).toBeVisible();
  await page.getByRole('button', { name: 'Hottest two' }).click();
  await expect(page.locator('#status')).toHaveText(/series/);
  expect(errors).toEqual([]);
});

test('bit stream decodes fields', async ({ page }) => {
  await open(page);
  await page.getByRole('combobox', { name: 'Samples' }).selectOption('8');
  await expect(page.locator('#ratio')).toContainText('8 samples in');
  await page.locator('#bits span').nth(1).hover();
  await expect(page.locator('#field')).toContainText('sample 0, v0, 64 bits');
  await page.locator('#bits span').nth(2).focus();
  await expect(page.locator('#field')).toContainText('delta of delta');
});
