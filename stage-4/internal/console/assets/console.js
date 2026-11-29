// The operations console. It reads the day through the public API and writes
// everything it receives as text, so ids may be any string.
'use strict';

(() => {
  const byTestId = (id) => document.querySelector(`[data-testid="${id}"]`);
  const byId = (id) => document.getElementById(id);

  const ui = {
    form: byId('access'),
    token: byTestId('console-token'),
    refresh: byTestId('console-refresh'),
    tokenError: byTestId('console-error'),
    failure: byId('failure'),
    failureTitle: byId('failure-title'),
    failureDetail: byId('failure-detail'),
    progress: byId('progress'),
    welcome: byId('welcome'),
    day: byId('day'),
    summary: byId('summary'),
    couriersBoard: byId('couriers-board'),
    fleet: byId('fleet'),
    couriers: byTestId('couriers'),
    couriersEmpty: byId('couriers-empty'),
    filter: byTestId('orders-status'),
    orders: byTestId('orders'),
    ordersEmpty: byId('orders-empty'),
    ordersMore: byId('orders-more'),
  };

  const STATUS_LABELS = {
    idle: 'Idle', to_pickup: 'To pickup', to_dropoff: 'To drop-off',
    placed: 'placed', dispatched: 'dispatched', picked_up: 'picked up', delivered: 'delivered',
    cancelled: 'cancelled',
  };

  const SUMMARY_FIELDS = ['at', 'accepted', 'delivered', 'cancelled', 'value'];

  const ordersHint = ui.ordersEmpty.textContent;

  // The token last opened, null while there is none that may show the day.
  let token = null;
  let shown = false;     // whether a day is on the page
  let loading = false;
  let generation = 0;    // only the newest read may change the page
  let controller = null;

  class TokenRejected extends Error {}

  // A header carries bytes, and the service compares the bytes of the token as
  // UTF-8, so each byte travels as one character.
  function bearer(value) {
    const bytes = new TextEncoder().encode(value);
    return 'Bearer ' + Array.from(bytes, (b) => String.fromCharCode(b)).join('');
  }

  // Control characters cannot travel in a header, so no such token can work.
  const unsendable = /[\u0000-\u0008\u000a-\u001f\u007f]/;

  async function read(path, signal) {
    const response = await fetch(path, {
      headers: { Authorization: bearer(token) }, cache: 'no-store', signal,
    });
    if (response.status === 401 || response.status === 403) throw new TokenRejected();
    if (!response.ok) throw new Error(`${path.split('?')[0]} answered ${response.status}`);
    return response.json();
  }

  async function load() {
    const mine = ++generation;
    if (controller) controller.abort();
    controller = new AbortController();
    const { signal } = controller;
    const status = ui.filter.value;
    setLoading(true);
    try {
      if (unsendable.test(token)) throw new TokenRejected();
      const orders = '/orders?limit=50' + (status ? `&status=${encodeURIComponent(status)}` : '');
      const [summary, fleet, list] = await Promise.all([
        read('/summary', signal), read('/couriers', signal), read(orders, signal),
      ]);
      if (mine !== generation) return;
      renderSummary(summary);
      renderCouriers(fleet.couriers);
      renderOrders(list, status);
      setShown(true);
      ui.welcome.hidden = true;
      ui.tokenError.hidden = true;
      ui.failure.hidden = true;
      setLoading(false);
    } catch (error) {
      if (mine !== generation) return;
      controller.abort();
      setLoading(false);
      if (error instanceof TokenRejected) {
        token = null;
        clearDay();
        ui.welcome.hidden = false;
        ui.failure.hidden = true;
        ui.tokenError.hidden = false;
      } else {
        showFailure(error);
      }
    }
  }

  function setLoading(value) {
    loading = value;
    ui.progress.hidden = !value;
    // With no day on the page yet, the wait takes the middle of it.
    ui.progress.classList.toggle('alone', !shown);
    document.body.classList.toggle('is-loading', value);
    ui.day.setAttribute('aria-busy', String(value));
    if (!value) ui.orders.classList.remove('is-pending');
  }

  function showFailure(error) {
    ui.failureTitle.textContent = shown ? 'Could not refresh.' : 'Could not read the day.';
    const reason = error instanceof TypeError ? 'The service could not be reached.' : `${error.message}.`;
    ui.failureDetail.textContent = shown
      ? `${reason} What you see is the day as last read.`
      : `${reason} Choose Open to try again.`;
    ui.failure.hidden = false;
    if (!shown) {
      clearDay();
      ui.welcome.hidden = false;
    } else if (ui.orders.childElementCount === 0) {
      // A list emptied for a new filter says why it stays empty.
      ui.ordersEmpty.textContent = 'The orders could not be read.';
      ui.ordersEmpty.hidden = false;
    }
  }

  // Without a day only the choice of orders to list is on the page.
  function setShown(value) {
    shown = value;
    document.body.classList.toggle('closed', !value);
    ui.summary.hidden = !value;
    ui.couriersBoard.hidden = !value;
  }

  function clearDay() {
    setShown(false);
    for (const field of SUMMARY_FIELDS) byTestId(`summary-${field}`).textContent = '';
    for (const note of ui.day.querySelectorAll('.note')) note.textContent = '';
    ui.fleet.replaceChildren();
    ui.couriers.replaceChildren();
    ui.orders.replaceChildren();
    ui.couriersEmpty.hidden = true;
    ui.ordersEmpty.textContent = ordersHint;
    ui.ordersEmpty.hidden = false;
    ui.ordersMore.hidden = true;
  }

  // ---- rendering ----

  function element(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function tagged(node, testId) {
    node.setAttribute('data-testid', testId);
    return node;
  }

  const clock = (seconds) => {
    const pad = (n) => String(n).padStart(2, '0');
    const days = Math.floor(seconds / 86400);
    const text = `${pad(Math.floor(seconds / 3600) % 24)}:${pad(Math.floor(seconds / 60) % 60)}`;
    return days > 0 ? `+${days}d ${text}` : text;
  };

  const shekels = (agorot) => (agorot < 0 ? '−₪' : '₪') +
    (Math.abs(agorot) / 100).toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 });

  const elapsed = (seconds) => {
    const hours = Math.floor(seconds / 3600);
    const minutes = Math.floor(seconds / 60) % 60;
    return hours > 0 ? `${hours} h ${minutes} min into the day` : `${minutes} min into the day`;
  };

  function renderSummary(summary) {
    for (const field of SUMMARY_FIELDS) {
      const figure = byTestId(`summary-${field}`);
      figure.textContent = String(summary[field]);
      figure.classList.toggle('long', figure.textContent.length > 10);
    }
    byId('note-at').textContent = elapsed(summary.at);
    const open = summary.accepted - summary.delivered - summary.cancelled;
    byId('note-accepted').textContent = open === 1 ? '1 still to deliver' : `${open} still to deliver`;
    const share = (n) => `${Math.floor((100 * n) / summary.accepted)}% of accepted orders`;
    byId('note-delivered').textContent = summary.accepted ? share(summary.delivered) : 'no orders yet';
    byId('note-cancelled').textContent = summary.cancelled ? share(summary.cancelled) : 'none so far';
    byId('note-value').textContent = shekels(summary.value);
    byTestId('summary-value').classList.toggle('negative', summary.value < 0);
  }

  const badge = (status, testId) => tagged(element('span', `badge badge-${status}`, status), testId);

  function courierRow(courier) {
    const id = courier.courier_id;
    const row = tagged(element('div', 'row courier-grid'), `courier-${id}`);
    row.classList.toggle('offline', courier.offline);
    row.append(element('span', 'id', id));
    row.append(badge(courier.status, `courier-${id}-status`));

    const load = element('span', 'load');
    const held = courier.order_ids.length;
    load.append(tagged(element('span', 'load-text', `${held}/${courier.capacity}`), `courier-${id}-load`));
    const pips = element('span', 'pips');
    pips.setAttribute('aria-hidden', 'true');
    for (let i = 0; i < courier.capacity; i++) pips.append(element('i', i < held ? 'full' : ''));
    load.append(pips);
    row.append(load);

    const hours = courier.shift ? `${courier.shift.start}-${courier.shift.end}` : '';
    const shift = tagged(element('span', 'shift', hours), `courier-${id}-shift`);
    // Times too long for their column take a line of their own; a courier
    // without a shift needs no room for one.
    row.classList.toggle('long-shift', hours.length > 13);
    row.classList.toggle('no-shift', hours === '');
    row.append(shift);

    const route = tagged(element('span', 'route'), `courier-${id}-route`);
    courier.route.forEach((stop, i) => {
      if (i > 0) route.append(element('span', 'then', ' > '));
      route.append(element('span', `stop stop-${stop.action}`, `${stop.action} ${stop.order_id}`));
    });
    // A courier that has stopped taking work is marked where its work is shown.
    const way = element('span', 'way');
    if (courier.offline) {
      const mark = element('span', 'off-mark', 'offline');
      mark.title = 'Takes no more orders today';
      way.append(mark);
    }
    way.append(route);
    row.append(way);
    return row;
  }

  function renderCouriers(couriers) {
    const counts = { idle: 0, to_pickup: 0, to_dropoff: 0 };
    let offline = 0;
    const rows = document.createDocumentFragment();
    for (const courier of couriers) {
      counts[courier.status] += 1;
      if (courier.offline) offline += 1;
      rows.append(courierRow(courier));
    }
    ui.couriers.replaceChildren(rows);
    ui.couriersEmpty.hidden = couriers.length > 0;
    const chip = (kind, n, label) => {
      const item = element('li', `chip chip-${kind}`);
      item.append(element('b', '', String(n)), ` ${label}`);
      return item;
    };
    const chips = Object.entries(counts).map(([status, n]) => chip(status, n, STATUS_LABELS[status].toLowerCase()));
    // Offline couriers are also counted above, by what they are still doing.
    if (offline > 0) chips.push(chip('offline', offline, 'offline'));
    ui.fleet.replaceChildren(...chips);
  }

  function orderRow(order) {
    const id = order.order_id;
    const row = tagged(element('div', 'row order-grid'), `order-${id}`);
    row.append(element('span', 'id', id));
    row.append(badge(order.status, `order-${id}-status`));
    row.append(tagged(element('span', 'courier-ref', order.courier_id || ''), `order-${id}-courier`));
    row.classList.toggle('cancelled', order.status === 'cancelled');
    row.append(element('span', 'price', shekels(order.price)));
    row.append(element('span', 'promised', clock(order.promised_by)));
    return row;
  }

  function renderOrders(list, status) {
    const rows = document.createDocumentFragment();
    for (const order of list.orders) rows.append(orderRow(order));
    ui.orders.replaceChildren(rows);
    if (status === 'cancelled') {
      ui.ordersEmpty.textContent = 'No orders have been cancelled.';
    } else {
      ui.ordersEmpty.textContent = status
        ? `No orders are ${STATUS_LABELS[status]} right now.`
        : 'No orders have been placed yet.';
    }
    ui.ordersEmpty.hidden = list.orders.length > 0;
    ui.ordersMore.hidden = !list.has_more;
  }

  // ---- actions ----

  ui.form.addEventListener('submit', (event) => {
    event.preventDefault();
    // Nothing of an earlier day stays up while another token is being tried.
    clearDay();
    ui.welcome.hidden = true;
    ui.tokenError.hidden = true;
    ui.failure.hidden = true;
    token = ui.token.value;
    load();
  });

  ui.refresh.addEventListener('click', () => {
    if (token !== null && (shown || loading)) load();
  });

  ui.filter.addEventListener('change', () => {
    if (token === null || !(shown || loading)) return;
    // Rows of the previous filter would be wrong from this moment on.
    ui.orders.replaceChildren();
    ui.orders.classList.add('is-pending');
    ui.ordersEmpty.hidden = true;
    ui.ordersMore.hidden = true;
    load();
  });
})();
