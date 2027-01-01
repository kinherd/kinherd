// SPDX-License-Identifier: Apache-2.0

/** Filters, sorting and the live registry for the table that _Explorer.astro renders. */
import { facets, fetchLiveRegistry, filterRows, sortRows, toRows, type Filters, type Row, type SortDir, type SortKey } from '../../lib/registry';
import { rowHtml } from './_table';

const root = document.querySelector<HTMLElement>('[data-registry]')!;
const $ = <T extends HTMLElement>(selector: string) => root.querySelector<T>(selector)!;
const form = $<HTMLFormElement>('form');
const more = $<HTMLButtonElement>('[data-more]');
const clear = $<HTMLButtonElement>('[data-clear]');
const sortSelect = $<HTMLSelectElement>('[data-sort]');
const fields = [...form.querySelectorAll<HTMLInputElement | HTMLSelectElement>('[name]')];
const headers = [...root.querySelectorAll<HTMLElement>('th[data-key]')];

let rows: Row[] = JSON.parse($('[data-rows]').textContent!);
// Kept apart from the fields: a filter from the address may name a value that only the live registry has.
let filters = Object.fromEntries(new URLSearchParams(location.search)) as Record<string, string>;
let sort: { key: SortKey; dir: SortDir } = { key: 'status', dir: 'asc' };

function render() {
  const shown = sortRows(filterRows(rows, filters as Filters), sort.key, sort.dir);
  $('tbody').innerHTML =
    shown.map(rowHtml).join('') ||
    '<tr role="row" class="max-sm:block"><td role="cell" colspan="6" class="max-sm:block px-4 py-10 text-center text-muted">No results match these filters.</td></tr>';
  $('[data-testid=result-count]').textContent = `${shown.length} of ${rows.length} results`;
  clear.hidden = !fields.some((f) => filters[f.name]);
  sortSelect.value = `${sort.key} ${sort.dir}`;
  for (const th of headers) {
    const active = th.dataset['key'] === sort.key;
    th.ariaSort = active ? (sort.dir === 'asc' ? 'ascending' : 'descending') : 'none';
    th.querySelector('[aria-hidden]')!.textContent = active ? (sort.dir === 'asc' ? '↑' : '↓') : '↕';
  }
}

const fillFields = () => fields.forEach((f) => (f.value = filters[f.name] ?? ''));

function filterBy(next: Record<string, string>) {
  filters = next;
  const query = new URLSearchParams(Object.entries(next).filter(([, v]) => v)).toString();
  history.replaceState(null, '', query ? `?${query}` : location.pathname);
  render();
}

function showMore(open: boolean) {
  more.ariaExpanded = String(open);
  $('[data-more-filters]').classList.toggle('max-sm:hidden', !open);
}

form.addEventListener('submit', (e) => e.preventDefault());
form.addEventListener('input', (e) => {
  if (e.target !== sortSelect) filterBy(Object.fromEntries(fields.map((f) => [f.name, f.value])));
});
more.addEventListener('click', () => showMore(more.ariaExpanded !== 'true'));
clear.addEventListener('click', () => {
  filterBy({});
  fillFields();
  fields[0]!.focus();
});
sortSelect.addEventListener('change', () => {
  const [key, dir] = sortSelect.value.split(' ') as [SortKey, SortDir];
  sort = { key, dir };
  render();
});
for (const th of headers) {
  const key = th.dataset['key'] as SortKey;
  th.querySelector('button')!.addEventListener('click', () => {
    sort = { key, dir: sort.key === key && sort.dir === 'asc' ? 'desc' : 'asc' };
    render();
  });
}

fillFields();
if (fields.some((f) => f instanceof HTMLSelectElement && filters[f.name])) showMore(true);
if (location.search) render();

fetchLiveRegistry(root.dataset['hub']!).then(
  (live) => {
    rows = toRows(live);
    for (const [name, values] of Object.entries(facets(rows))) {
      const select = $<HTMLSelectElement>(`[data-facet=${name}]`);
      select.replaceChildren(select.options[0]!, ...values.map((v) => new Option(v)));
    }
    fillFields();
    render();
    $('[data-source]').textContent = 'Live from the hub’s public registry';
    $('[data-source-dot]').classList.replace('bg-line-strong', 'bg-works');
  },
  () => {
    $('[data-source]').textContent += '. The live registry is not reachable right now.';
  },
);
