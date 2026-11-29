#!/usr/bin/env python3
"""Checks the operations console in a real browser and takes screenshots.

    python3 check_console.py --url http://localhost:8080 --shots /tmp/shots

Needs Python with Playwright and Chromium. It resets the service it is pointed
at, so never point it at data worth keeping.
"""
import argparse
import json
import pathlib
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

from playwright.sync_api import expect, sync_playwright

OPS = "ops-sécret-א"
STATUSES = ["", "placed", "dispatched", "picked_up", "delivered", "cancelled"]
FIELDS = ("at", "accepted", "delivered", "cancelled", "value")
HOSTILE = ['c<img src=x onerror="window.pwned=1">', 'c "quoted" \\ back', "c/slash?#%", "שליח א",
           "<script>window.pwned=1</script>"]


class Service:
    def __init__(self, base):
        self.base, self.keys = base.rstrip("/"), 0

    def call(self, method, path, token=None, body=None, key=False):
        request = urllib.request.Request(self.base + path, method=method,
                                         data=None if body is None else json.dumps(body).encode())
        if token is not None:
            # The header carries the token's UTF-8 bytes.
            request.add_header("Authorization", "Bearer " + token.encode().decode("latin-1"))
        if key:
            self.keys += 1
            request.add_header("Idempotency-Key", f"k{self.keys}-{time.time_ns()}")
        try:
            with urllib.request.urlopen(request, timeout=15) as response:
                data = response.read()
                return response.status, json.loads(data) if data else None
        except urllib.error.HTTPError as error:
            return error.code, json.loads(error.read())

    def ok(self, method, path, token=None, body=None, key=False):
        status, data = self.call(method, path, token, body, key)
        assert status in (200, 201, 204), (method, path, status, data)
        return data


# Shifts of the seeded couriers in turn: none, ordinary ones, and the longest.
SHIFTS = [None, {"start": 0, "end": 28800}, {"start": 3600, "end": 86400}, None,
          {"start": 86400, "end": 90000}, {"start": 0, "end": 9007199254740991},
          {"start": 9007199254740990, "end": 9007199254740991}]


def seed(service, couriers, restaurants, orders, ids=(), horizon=3000, shifts=SHIFTS, disrupted=True):
    """A world with couriers of every capacity and shift and a day part of the way
    along. A disrupted day also has orders from two restaurants, cancellations,
    couriers that have gone offline and reports that were taken back."""
    names = list(ids) + [f"c{i:03d}" for i in range(couriers - len(ids))]
    world = {
        "restaurants": [{"restaurant_id": f"r{i}", "location": {"x": 20 + (i * 7) % 40, "y": 20 + (i * 11) % 40},
                         "prep_seconds": 300} for i in range(restaurants)],
        "couriers": [{"courier_id": n, "token": f"tok{i}", "capacity": 1 + i % 4,
                      "location": {"x": 20 + (i * 13) % 40, "y": 20 + (i * 5) % 40},
                      **({"shift": shifts[i % len(shifts)]} if shifts and shifts[i % len(shifts)] else {})}
                     for i, n in enumerate(names)],
        "customers": [{"customer_id": "u1", "token": "customer-token"}],
        "ops_token": OPS,
    }
    service.ok("POST", "/_test/reset", body=world)
    placed = []
    clock = 0
    stopped = 0
    for i in range(orders):
        clock += max(1, horizon // max(orders, 1))
        order = {"restaurant_id": f"r{i % restaurants}",
                 "dropoff": {"x": 20 + (i * 17) % 40, "y": 20 + (i * 3) % 40},
                 "price": 2000 + (i * 937) % 9000, "at": clock}
        if disrupted and restaurants > 1 and i % 3 == 1:
            order["second_restaurant_id"] = f"r{(i + 1) % restaurants}"
        status, data = service.call("POST", "/orders", "customer-token", order, key=True)
        if status == 201:
            placed.append(data["order"]["order_id"])
            if disrupted and i % 4 == 3:
                # Refused as too late if the order has been dispatched at once.
                service.call("POST", f"/orders/{placed[-1]}/cancel", "customer-token", {"at": clock}, key=True)
        if i % 4 == 0:
            service.ok("POST", "/ticks", OPS, {"at": clock}, key=True)
            advance(service, names, clock)
        if disrupted and i % 17 == 16 and stopped < len(names) // 5:
            index = (stopped * 5 + 2) % len(names)
            service.call("POST", f"/couriers/{urllib.parse.quote(names[index], safe='')}/reports", f"tok{index}",
                         {"event": "offline", "at": clock}, key=True)
            stopped += 1
    if disrupted:
        # Some orders that wait are cancelled at the end.
        waiting = service.ok("GET", "/orders?status=placed&limit=200", OPS)["orders"]
        for order in waiting[:: 3]:
            service.ok("POST", f"/orders/{order['order_id']}/cancel", "customer-token", {"at": clock}, key=True)
    return names, placed, clock


def advance(service, names, clock):
    """Couriers report the stops that are due, as far as the clock allows."""
    for index, name in enumerate(names):
        courier = service.ok("GET", "/couriers/" + urllib.parse.quote(name, safe=""), OPS)
        if not courier["route"] or (index + clock // 60) % 3:
            continue
        stop = courier["route"][0]
        order = service.ok("GET", "/orders/" + stop["order_id"], OPS)
        ready = {"pickup": order["ready_at"], "second_pickup": order["second_ready_at"]}.get(stop["action"], 0)
        if clock < ready:
            continue
        event = {"pickup": "picked_up", "second_pickup": "second_picked_up", "dropoff": "delivered"}[stop["action"]]
        report = {"event": event, "order_id": stop["order_id"], "at": clock}
        path = f"/couriers/{urllib.parse.quote(name, safe='')}/reports"
        service.ok("POST", path, f"tok{index}", report, key=True)
        if (index + clock // 60) % 11 == 0:
            service.ok("POST", path, f"tok{index}", {**report, "event": "undo"}, key=True)


def tid(page, name):
    quoted = name.replace("\\", "\\\\").replace('"', '\\"')
    return page.locator(f'[data-testid="{quoted}"]')


def rows(page, container):
    return tid(page, container).evaluate("c => [...c.children].map(r => r.dataset.testid)")


def check_day(page, service, status=""):
    """Everything on the page equals what the API says."""
    summary = service.ok("GET", "/summary", OPS)
    for field in FIELDS:
        expect(tid(page, f"summary-{field}")).to_have_text(str(summary[field]))
        expect(tid(page, f"summary-{field}")).to_be_visible()
    couriers = service.ok("GET", "/couriers", OPS)["couriers"]
    expect(tid(page, "couriers").locator(":scope > *")).to_have_count(len(couriers))
    assert rows(page, "couriers") == [f"courier-{c['courier_id']}" for c in couriers]
    shown = tid(page, "couriers").evaluate("""c => [...c.children].map(row => {
        const part = (s) => [...row.querySelectorAll('[data-testid]')]
            .find(e => e.dataset.testid === row.dataset.testid + '-' + s).textContent;
        const mark = row.querySelector('.off-mark');
        return [part('status'), part('load'), part('route'), part('shift'),
                !!mark && mark.offsetParent !== null && mark.textContent === 'offline'];
    })""")
    for courier, (state, load, route, shift, marked) in zip(couriers, shown):
        assert marked == courier["offline"], (courier, marked)
        want = " > ".join(f"{s['action']} {s['order_id']}" for s in courier["route"])
        hours = f"{courier['shift']['start']}-{courier['shift']['end']}" if courier["shift"] else ""
        assert [state, load, route, shift] == [
            courier["status"], f"{len(courier['order_ids'])}/{courier['capacity']}", want, hours], (
            courier, state, load, route, shift)
    check_orders(page, service, status)


def check_orders(page, service, status):
    query = "/orders?limit=50" + (f"&status={status}" if status else "")
    orders = service.ok("GET", query, OPS)["orders"]
    expect(tid(page, "orders").locator(":scope > *")).to_have_count(len(orders))
    assert rows(page, "orders") == [f"order-{o['order_id']}" for o in orders]
    for order in orders[:12]:
        expect(tid(page, f"order-{order['order_id']}-status")).to_have_text(order["status"])
        expect(tid(page, f"order-{order['order_id']}-courier")).to_have_text(order["courier_id"] or "")


def nothing_shown(page):
    for field in FIELDS:
        expect(tid(page, f"summary-{field}")).to_be_hidden()
        expect(tid(page, f"summary-{field}")).to_have_text("")
    expect(tid(page, "couriers").locator(":scope > *")).to_have_count(0)
    expect(tid(page, "orders").locator(":scope > *")).to_have_count(0)
    assert page.locator('[data-testid^="courier-"], [data-testid^="order-"]').count() == 0


def open_with(page, token):
    tid(page, "console-token").fill(token)
    tid(page, "console-open").click()


def settled(page):
    expect(page.locator("#progress")).to_be_hidden()


def no_sideways_scroll(page):
    extra = page.evaluate("document.documentElement.scrollWidth - document.documentElement.clientWidth")
    assert extra <= 0, f"the page scrolls sideways by {extra}px"


WIDTHS = [(320, 640), (356, 760), (390, 844), (720, 900), (768, 1024), (1020, 800), (1150, 800), (1151, 800),
          (1152, 800), (1280, 720), (1280, 800), (1366, 768), (1420, 800), (1440, 900), (1920, 1080)]

# Day values and times from the ordinary to the longest that can occur.
FIGURES = [
    {"at": 86400, "accepted": 5000, "delivered": 4999, "cancelled": 1, "value": -14543817},
    {"at": 86400, "accepted": 5000, "delivered": 5000, "cancelled": 0, "value": -250000000},
    {"at": 9999999999, "accepted": 5000, "delivered": 0, "cancelled": 5000, "value": 500000000},
    {"at": 9007199254740991, "accepted": 5000, "delivered": 0, "cancelled": 4999, "value": -250000000},
]

MEASURE = """() => {
  const lines = (node) => {
    const range = document.createRange();
    range.selectNodeContents(node);
    return new Set([...range.getClientRects()].filter(r => r.width > 0).map(r => Math.round(r.top))).size;
  };
  const clipped = (n) => n.scrollWidth > n.clientWidth + 0.5;
  const all = (s) => [...document.querySelectorAll(s)];
  const shownOnly = (list) => list.filter(n => n.offsetParent !== null);
  const orders = document.querySelector('[data-testid="orders"]');
  const box = orders.getBoundingClientRect();
  const inView = [...orders.children].filter(row => {
    const r = row.getBoundingClientRect();
    return r.top >= box.top - 1 && r.bottom <= Math.min(box.bottom, innerHeight) + 1;
  }).length;
  const bad = [];
  const note = (what, n) => bad.push(`${what}: ${JSON.stringify(n.textContent.slice(0, 40))}`);
  for (const n of all('.figure')) { if (lines(n) > 1) note('figure broken', n); if (clipped(n)) note('figure clipped', n); }
  for (const n of all('.order-grid.row .id')) { if (lines(n) > 1) note('order id broken', n); if (clipped(n)) note('order id clipped', n); }
  for (const n of all('.order-grid.row > .badge, .courier-grid.row > .badge, .price, .promised, .load-text, .stop, .off-mark, .chip')) {
    if (lines(n) > 1) note('cell broken', n);
  }
  for (const n of shownOnly(all('.shift'))) { if (lines(n) > 1) note('shift broken', n); if (clipped(n)) note('shift clipped', n); }
  for (const n of shownOnly(all('.columns > span'))) { if (clipped(n) || lines(n) > 1) note('header overflows', n); }
  for (const n of all('.row, .board-head, .metric, .way, .summary')) { if (clipped(n)) note('content overflows', n); }
  for (const way of all('.way')) {
    const parts = [...way.children].map(c => c.getBoundingClientRect()).filter(r => r.width && r.height);
    if (parts.length === 2 && parts[0].right > parts[1].left + 1) note('offline mark overlaps the route', way);
  }
  // The cards of the summary fill their lines evenly.
  const cards = all('.metric').filter(n => n.offsetParent !== null).map(n => n.getBoundingClientRect());
  if (cards.length) {
    const right = Math.max(...cards.map(r => r.right)), lines = new Map();
    for (const r of cards) lines.set(Math.round(r.top), Math.max(lines.get(Math.round(r.top)) || 0, r.right));
    if (cards.length !== 5 || [...lines.values()].some(v => right - v > 1)) {
      bad.push('summary cards: ' + JSON.stringify([cards.length, [...lines.values()]]));
    }
  }
  for (const row of all('.row')) {
    const cells = [...row.children].map(c => c.getBoundingClientRect()).filter(r => r.width && r.height);
    for (let i = 0; i < cells.length; i++) for (let j = i + 1; j < cells.length; j++) {
      const a = cells[i], b = cells[j];
      if (a.left < b.right - 1 && b.left < a.right - 1 && a.top < b.bottom - 1 && b.top < a.bottom - 1) note('cells overlap', row);
    }
  }
  if (innerWidth > 720) {
    // The unit beside a label is smaller type, so height tells lines better than tops.
    for (const n of all(".metric h2")) {
      if (n.offsetParent !== null && n.offsetHeight > 1.5 * parseFloat(getComputedStyle(n).lineHeight)) {
        note("summary label broken", n);
      }
    }
  }
  const sideways = document.documentElement.scrollWidth - document.documentElement.clientWidth;
  return { bad: [...new Set(bad)], sideways, inView };
}"""


def answer(body):
    """A route handler that answers with the given JSON."""
    return lambda route: route.fulfill(status=200, content_type="application/json", body=body)


def check_layout(browser, service, base, shots, ok):
    """Nothing breaks, clips or overflows at any width, whatever the figures and ids."""
    long_ids = ["courier-with-a-very-long-identifier-that-has-no-break-" + "x" * 60, "a rather long courier name with spaces"]
    seed(service, 60, 6, 0, ids=long_ids + HOSTILE[:2])
    # Dear orders that nobody ever reports on, so that the real value is far below zero.
    for i in range(240):
        service.call("POST", "/orders", "customer-token", {
            "restaurant_id": f"r{i % 6}", "dropoff": {"x": 20 + (i * 17) % 40, "y": 20 + (i * 3) % 40},
            "price": 100000, "at": 10 * i}, key=True)
        if i % 6 == 0:
            service.ok("POST", "/ticks", OPS, {"at": 10 * i}, key=True)
    service.ok("POST", "/ticks", OPS, {"at": 400000}, key=True)
    context = browser.new_context(viewport={"width": 1280, "height": 720})
    page = context.new_page()
    page.goto(base + "/console")
    open_with(page, OPS)
    expect(tid(page, "summary-at")).to_have_text("400000")
    settled(page)
    value = int(tid(page, "summary-value").inner_text())
    assert value < -10000, value
    seen = {}
    for index, figures in enumerate([None] + FIGURES):
        if figures:
            body = json.dumps({**figures, "restaurant_total": 0, "courier_total": 0, "platform_total": 0})
            page.unroute("**/summary")
            page.route("**/summary", answer(body))
            tid(page, "console-refresh").click()
            expect(tid(page, "summary-value")).to_have_text(str(figures["value"]))
            expect(tid(page, "summary-at")).to_have_text(str(figures["at"]))
            settled(page)
        for width, height in WIDTHS:
            page.set_viewport_size({"width": width, "height": height})
            page.wait_for_timeout(60)
            page.evaluate("window.scrollTo(0, 0)")
            measured = page.evaluate(MEASURE)
            assert not measured["bad"] and measured["sideways"] <= 0, (width, height, figures, measured)
            seen[(width, height)] = measured["inView"]
            if index in (0, 2, 4):
                name = ["real", "", "ten-characters", "", "longest"][index]
                page.screenshot(path=shots / f"layout-{width}x{height}-{name}.png")
                if index == 2 and width in (320, 768, 1152, 1280):
                    page.screenshot(path=shots / f"layout-{width}x{height}-{name}-full.png", full_page=True)
    ok(f"layout: ids and figures stay whole at {len(WIDTHS)} sizes with {len(FIGURES) + 1} sets of figures")

    # With ordinary ids the list of orders has room to be read on laptop screens.
    page.unroute("**/summary")
    seed(service, 40, 8, 120)
    open_with(page, OPS)
    expect(tid(page, "orders").locator(":scope > *")).to_have_count(50)
    settled(page)
    for width, height in WIDTHS:
        page.set_viewport_size({"width": width, "height": height})
        page.wait_for_timeout(60)
        page.evaluate("window.scrollTo(0, 0)")
        measured = page.evaluate(MEASURE)
        assert not measured["bad"] and measured["sideways"] <= 0, (width, height, measured)
        seen[(width, height)] = measured["inView"]
        page.screenshot(path=shots / f"layout-{width}x{height}-ordinary.png")
    print("    order rows in view without scrolling:", {f"{w}x{h}": n for (w, h), n in seen.items()})
    assert seen[(1280, 720)] >= 10 and seen[(1280, 800)] >= 12 and seen[(1366, 768)] >= 11, seen
    ok("layout: ordinary day, at least 10 order rows in view at 1280x720")
    context.close()


def states(page, service, shots, label, ok):
    """A second pickup in a route, a courier that has gone offline while it
    finishes its route, one that stopped with nothing to do, and a cancelled
    order."""
    service.ok("POST", "/_test/reset", body={
        "restaurants": [{"restaurant_id": "r1", "location": {"x": 10, "y": 10}, "prep_seconds": 600},
                        {"restaurant_id": "r2", "location": {"x": 14, "y": 10}, "prep_seconds": 900}],
        "couriers": [{"courier_id": "c1", "location": {"x": 10, "y": 10}, "token": "t1", "capacity": 3},
                     {"courier_id": "c2", "location": {"x": 90, "y": 90}, "token": "t2",
                      "shift": {"start": 0, "end": 28800}},
                     {"courier_id": "c3", "location": {"x": 12, "y": 12}, "token": "t3"}],
        "customers": [{"customer_id": "u1", "token": "customer-token"}], "ops_token": OPS})
    service.ok("POST", "/couriers/c3/reports", "t3", {"event": "offline", "at": 0}, key=True)

    def place(at, **more):
        order = {"restaurant_id": "r1", "dropoff": {"x": 20, "y": 14}, "price": 9000, "at": at, **more}
        return service.ok("POST", "/orders", "customer-token", order, key=True)["order"]["order_id"]

    first = place(0, second_restaurant_id="r2")
    second = place(10)
    late = place(20, scheduled_for=40000)
    service.ok("POST", f"/orders/{late}/cancel", "customer-token", {"at": 30}, key=True)
    record = service.ok("GET", "/couriers/c1", OPS)
    assert first in record["order_ids"], record
    holder = service.ok("GET", "/couriers/c1", OPS)
    if holder["route"][0]["action"] == "pickup":
        service.ok("POST", "/couriers/c1/reports", "t1",
                   {"event": "picked_up", "order_id": holder["route"][0]["order_id"], "at": 900}, key=True)
    service.ok("POST", "/couriers/c1/reports", "t1", {"event": "offline", "at": 900}, key=True)
    tid(page, "orders-status").select_option("")
    open_with(page, OPS)
    expect(tid(page, "summary-cancelled")).to_have_text("1")
    settled(page)
    check_day(page, service)
    expect(tid(page, "courier-c1-route")).to_contain_text(f"second_pickup {first}")
    expect(tid(page, "courier-c1").locator(".off-mark")).to_be_visible()
    expect(tid(page, "courier-c3").locator(".off-mark")).to_be_visible()
    expect(tid(page, "courier-c2").locator(".off-mark")).to_have_count(0)
    expect(tid(page, f"order-{late}-status")).to_have_text("cancelled")
    expect(page.locator(".chip-offline")).to_have_text("2 offline")
    no_sideways_scroll(page)
    page.screenshot(path=shots / f"{label}-11-stage4-states.png", full_page=True)
    tid(page, "orders-status").select_option("cancelled")
    settled(page)
    check_orders(page, service, "cancelled")
    assert rows(page, "orders") == [f"order-{late}"]
    page.screenshot(path=shots / f"{label}-12-cancelled.png", full_page=True)
    service.ok("POST", "/_test/reset", body={"restaurants": [], "couriers": [], "customers": [], "ops_token": OPS})
    tid(page, "console-refresh").click()
    expect(tid(page, "orders").locator(":scope > *")).to_have_count(0)
    expect(page.locator("#orders-empty")).to_have_text("No orders have been cancelled.")
    tid(page, "orders-status").select_option("")
    settled(page)
    ok(f"{label}: second pickups, offline couriers and cancelled orders are shown")


# Where the parts of every courier row stand, and how many lines its route takes.
ALIGNMENT = """() => [...document.querySelectorAll('.courier-grid.row')].map(row => {
  const box = (s) => row.querySelector(s).getBoundingClientRect();
  const range = document.createRange();
  range.selectNodeContents(row.querySelector('.route'));
  const tops = [...range.getClientRects()].filter(r => r.width > 0).map(r => r.top).sort((a, b) => a - b);
  const lines = tops.filter((t, i) => i === 0 || t - tops[i - 1] > 8).length;
  const mid = (b) => (b.top + b.bottom) / 2;
  const id = box('.id'), badge = box('.badge'), load = box('.load'), shift = box('.shift');
  const text = row.querySelector('.shift').textContent;
  return {courier: row.dataset.testid, shift: text, lines: Math.max(lines, 1),
          badge: mid(badge) - mid(id), load: mid(load) - mid(id),
          pair: text ? (load.top + shift.bottom) / 2 - mid(id) : 0,
          below: text ? shift.top - load.bottom : 0,
          under: text ? shift.top - Math.max(id.bottom, badge.bottom, load.bottom) : 0};
})"""


def check_alignment(browser, service, base, shots, ok):
    """The load stands level with the courier id and status. With a shift, the load
    and the shift stand one above the other, centred on them together; a shift too
    long for that takes a line of its own under a level row."""
    days = {"no-shifts": [None],
            "mixed-shifts": [None, {"start": 0, "end": 28800}, None, {"start": 0, "end": 9007199254740991},
                             {"start": 0, "end": 86400}, {"start": 86400, "end": 90000}]}
    context = browser.new_context(viewport={"width": 1280, "height": 720})
    page = context.new_page()
    page.goto(base + "/console")
    for day, shifts in days.items():
        seed(service, 36, 6, 150, ids=["a rather long courier name that takes several lines"], horizon=600,
             shifts=shifts)
        marked = [c for c in service.ok("GET", "/couriers", OPS)["couriers"] if c["offline"]]
        assert marked, "no courier went offline"
        open_with(page, OPS)
        expect(tid(page, "couriers").locator(":scope > *")).to_have_count(36)
        settled(page)
        seen = {}
        for width, height in WIDTHS:
            page.set_viewport_size({"width": width, "height": height})
            page.wait_for_timeout(60)
            page.evaluate("window.scrollTo(0, 0)")
            for row in page.evaluate(ALIGNMENT):
                kind = "none" if not row["shift"] else "long" if len(row["shift"]) > 13 else "shift"
                seen.setdefault((kind, width > 720), set()).add(min(row["lines"], 4))
                where = (day, width, row)
                assert abs(row["badge"]) <= 1, where
                if kind == "shift" and width > 720:
                    assert abs(row["pair"]) <= 3.5 and -1 <= row["below"] <= 6, where
                else:
                    assert abs(row["load"]) <= 1, where
                    assert not row["shift"] or row["below"] >= -1, where
                    # A long shift stays with its courier, however tall the route makes the row.
                    assert kind != "long" or row["under"] <= 8, where
            if width in (320, 1151, 1280, 1920):
                page.screenshot(path=shots / f"align-{day}-{width}x{height}.png")
        wanted = {"none"} if day == "no-shifts" else {"none", "shift", "long"}
        assert {kind for kind, _ in seen} == wanted, (day, seen)
        for kind in wanted - {"long"}:
            assert {1, 2, 3, 4} <= seen[(kind, True)], (day, kind, seen)
        print(f"    route lines measured, {day}:",
              {f"{kind} {'desktop' if wide else 'narrow'}": sorted(n) for (kind, wide), n in sorted(seen.items())})
        ok(f"alignment: load level with the courier at {len(WIDTHS)} sizes, {day.replace('-', ' ')}")
    context.close()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--url", required=True)
    parser.add_argument("--shots", required=True)
    args = parser.parse_args()
    shots = pathlib.Path(args.shots)
    shots.mkdir(parents=True, exist_ok=True)
    service = Service(args.url)
    origin = urllib.parse.urlsplit(args.url).netloc
    done = []

    def ok(name):
        done.append(name)
        print("ok ", name, flush=True)

    with sync_playwright() as playwright:
        browser = playwright.chromium.launch()
        for label, viewport in (("desktop", {"width": 1440, "height": 900}), ("narrow", {"width": 390, "height": 844})):
            context = browser.new_context(viewport=viewport)
            page = context.new_page()
            problems, foreign = [], []
            page.on("pageerror", lambda e: problems.append(str(e)))
            page.on("console", lambda m: problems.append(m.text) if m.type == "error"
                    and "Failed to load resource" not in m.text else None)
            page.on("request", lambda r: foreign.append(r.url) if urllib.parse.urlsplit(r.url).netloc != origin
                    and not r.url.startswith("data:") else None)
            names, placed, clock = seed(service, 12, 6, 90, ids=HOSTILE)

            response = page.goto(args.url + "/console")
            assert response.status == 200 and "text/html" in response.headers["content-type"]
            nothing_shown(page)
            expect(tid(page, "console-error")).to_be_hidden()
            expect(page.locator("#welcome")).to_be_visible()
            expect(tid(page, "orders-status").locator("option")).to_have_count(6)
            assert tid(page, "orders-status").evaluate("s => [...s.options].map(o => o.value)") == STATUSES
            expect(tid(page, "orders-status")).to_be_visible()
            tid(page, "console-refresh").click()
            tid(page, "orders-status").select_option("delivered")
            tid(page, "orders-status").select_option("")
            page.wait_for_timeout(200)
            nothing_shown(page)
            no_sideways_scroll(page)
            page.screenshot(path=shots / f"{label}-1-before-open.png", full_page=True)
            ok(f"{label}: nothing is shown before a successful open")

            # A filter chosen beforehand applies to the day that is opened.
            tid(page, "orders-status").select_option("delivered")
            open_with(page, OPS)
            expect(tid(page, "summary-at")).to_be_visible()
            settled(page)
            expect(tid(page, "orders-status")).to_have_value("delivered")
            check_day(page, service, "delivered")
            open_with(page, "wrong")
            expect(tid(page, "console-error")).to_be_visible()
            settled(page)
            nothing_shown(page)
            expect(tid(page, "orders-status")).to_have_value("delivered")
            tid(page, "orders-status").select_option("")
            ok(f"{label}: the filter can be chosen before opening and is kept")

            for wrong in ("nonsense", "", "customer-token", "tok1", OPS + "x", "ünï"):
                open_with(page, wrong)
                expect(tid(page, "console-error")).to_be_visible()
                settled(page)
                nothing_shown(page)
                assert tid(page, "console-error").inner_text().strip()
            tid(page, "console-refresh").click()
            page.wait_for_timeout(200)
            nothing_shown(page)
            page.screenshot(path=shots / f"{label}-2-wrong-token.png", full_page=True)
            ok(f"{label}: wrong, customer, courier and empty tokens show only the error")

            open_with(page, OPS)
            expect(tid(page, "summary-at")).to_be_visible()
            settled(page)
            expect(tid(page, "console-error")).to_be_hidden()
            check_day(page, service)
            assert page.evaluate("window.pwned") is None
            for name in HOSTILE:
                expect(tid(page, f"courier-{name}").locator(".id")).to_have_text(name)
            no_sideways_scroll(page)
            page.screenshot(path=shots / f"{label}-3-day.png", full_page=True)
            page.screenshot(path=shots / f"{label}-3-day-viewport.png")
            ok(f"{label}: the day matches the API, hostile ids are plain text")

            for status in STATUSES[1:] + [""]:
                tid(page, "orders-status").select_option(status)
                settled(page)
                check_orders(page, service, status)
            tid(page, "orders-status").select_option("delivered")
            settled(page)
            page.screenshot(path=shots / f"{label}-4-filtered.png", full_page=True)
            ok(f"{label}: each filter shows the matching orders")

            clock += 4000
            service.ok("POST", "/ticks", OPS, {"at": clock}, key=True)
            advance(service, names, clock)
            tid(page, "console-token").fill("something else")
            tid(page, "console-refresh").click()
            expect(tid(page, "summary-at")).to_have_text(str(clock))
            settled(page)
            expect(tid(page, "orders-status")).to_have_value("delivered")
            expect(tid(page, "console-error")).to_be_hidden()
            check_day(page, service, "delivered")
            ok(f"{label}: refresh keeps the token and the filter")
            tid(page, "orders-status").select_option("")
            settled(page)

            # A failing request: the earlier day stays, and it is not a token error.
            page.route("**/couriers", lambda route: route.abort())
            tid(page, "console-refresh").click()
            expect(page.locator("#failure")).to_be_visible()
            expect(tid(page, "console-error")).to_be_hidden()
            expect(tid(page, "summary-at")).to_have_text(str(clock))
            page.screenshot(path=shots / f"{label}-5-refresh-failed.png")
            open_with(page, OPS)
            expect(page.locator("#failure")).to_be_visible()
            settled(page)
            nothing_shown(page)
            expect(tid(page, "console-error")).to_be_hidden()
            page.screenshot(path=shots / f"{label}-6-open-failed.png", full_page=True)
            page.unroute("**/couriers")
            page.route("**/summary", lambda route: route.fulfill(status=500, body="{}"))
            open_with(page, OPS)
            expect(page.locator("#failure")).to_be_visible()
            nothing_shown(page)
            page.unroute("**/summary")
            open_with(page, OPS)
            expect(tid(page, "summary-at")).to_have_text(str(clock))
            expect(page.locator("#failure")).to_be_hidden()
            ok(f"{label}: request failures are shown as such and recover")

            # A wrong token after a good one takes everything away.
            open_with(page, "wrong")
            expect(tid(page, "console-error")).to_be_visible()
            settled(page)
            nothing_shown(page)
            ok(f"{label}: a wrong token after a successful open shows no part of the day")

            # Late replies. Hold back the first read, answer the later one first.
            def hold(pattern, matches):
                held = []

                def handler(route):
                    if matches(route.request) and not held:
                        held.append(route)
                    else:
                        route.continue_()

                page.route(pattern, handler)
                return held

            def release(held):
                for route in held:
                    try:
                        route.continue_()
                    except Exception:  # the page has given the request up
                        pass
                page.wait_for_timeout(400)

            held = hold("**/summary", lambda r: True)
            open_with(page, OPS)
            expect(page.locator("#progress")).to_be_visible()
            page.screenshot(path=shots / f"{label}-7-loading.png")
            open_with(page, "wrong")
            expect(tid(page, "console-error")).to_be_visible()
            release(held)
            nothing_shown(page)
            expect(tid(page, "console-error")).to_be_visible()
            page.unroute("**/summary")
            ok(f"{label}: a late reply of an earlier open changes nothing")

            open_with(page, OPS)
            expect(tid(page, "summary-at")).to_be_visible()
            settled(page)
            held = hold("**/orders?*", lambda r: "status=delivered" in r.url)
            tid(page, "orders-status").select_option("delivered")
            page.wait_for_timeout(150)
            tid(page, "orders-status").select_option("placed")
            settled(page)
            release(held)
            check_orders(page, service, "placed")
            page.unroute("**/orders?*")
            held = hold("**/couriers", lambda r: True)
            tid(page, "console-refresh").click()
            page.wait_for_timeout(150)
            open_with(page, "wrong")
            expect(tid(page, "console-error")).to_be_visible()
            release(held)
            nothing_shown(page)
            page.unroute("**/couriers")
            # The late reply may also be a rejection of an older token.
            held = hold("**/summary", lambda r: True)
            open_with(page, "wrong")
            page.wait_for_timeout(150)
            open_with(page, OPS)
            expect(tid(page, "summary-at")).to_be_visible()
            release(held)
            expect(tid(page, "console-error")).to_be_hidden()
            expect(tid(page, "summary-at")).to_be_visible()
            page.unroute("**/summary")
            ok(f"{label}: late replies of filter changes, refreshes and old tokens are ignored")

            # What stage 4 adds, seen in one small day.
            states(page, service, shots, label, ok)

            # Idle couriers and empty lists.
            seed(service, 3, 2, 0)
            tid(page, "orders-status").select_option("")
            open_with(page, OPS)
            expect(tid(page, "courier-c000-status")).to_have_text("idle")
            expect(tid(page, "courier-c000-load")).to_have_text("0/1")
            expect(tid(page, "courier-c000-route")).to_have_text("")
            expect(tid(page, "courier-c000-route")).to_be_visible()
            expect(tid(page, "courier-c000-shift")).to_have_text("")
            expect(tid(page, "courier-c001-shift")).to_have_text("0-28800")
            expect(tid(page, "courier-c002-shift")).to_have_text("3600-86400")
            expect(tid(page, "orders").locator(":scope > *")).to_have_count(0)
            expect(page.locator("#orders-empty")).to_be_visible()
            check_day(page, service)
            page.screenshot(path=shots / f"{label}-8-idle-and-empty.png", full_page=True)
            service.ok("POST", "/_test/reset", body={"restaurants": [], "couriers": [], "customers": [], "ops_token": OPS})
            tid(page, "console-refresh").click()
            expect(page.locator("#couriers-empty")).to_be_visible()
            check_day(page, service)
            page.screenshot(path=shots / f"{label}-9-nothing-registered.png", full_page=True)
            ok(f"{label}: idle couriers and empty lists")

            # A full fleet.
            seed(service, 200, 20, 400, horizon=2400)
            tid(page, "orders-status").select_option("")
            started = time.time()
            open_with(page, OPS)
            expect(tid(page, "couriers").locator(":scope > *")).to_have_count(200)
            settled(page)
            took = time.time() - started
            check_day(page, service)
            no_sideways_scroll(page)
            tid(page, "courier-c199").scroll_into_view_if_needed()
            expect(tid(page, "courier-c199")).to_be_in_viewport()
            page.evaluate("window.scrollTo(0, 0); document.querySelector('[data-testid=couriers]').scrollTop = 0")
            page.screenshot(path=shots / f"{label}-10-200-couriers.png")
            page.screenshot(path=shots / f"{label}-10-200-couriers-full.png", full_page=True)
            ok(f"{label}: 200 couriers shown in {took:.2f}s")

            # Keyboard: Enter in the token field opens.
            open_with(page, "wrong")
            tid(page, "console-token").fill(OPS)
            tid(page, "console-token").press("Enter")
            expect(tid(page, "summary-at")).to_be_visible()
            ok(f"{label}: Enter opens")

            assert not foreign, f"requests to other hosts: {foreign}"
            assert not problems, f"page errors: {problems}"
            ok(f"{label}: no request left the service and the page raised no error")
            context.close()
        check_layout(browser, service, args.url, shots, ok)
        check_alignment(browser, service, args.url, shots, ok)
        browser.close()
    print(f"PASS  {len(done)} console checks, screenshots in {shots}")


if __name__ == "__main__":
    sys.exit(main())
