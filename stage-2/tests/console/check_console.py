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
STATUSES = ["", "placed", "dispatched", "picked_up", "delivered"]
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


def seed(service, couriers, restaurants, orders, ids=(), horizon=3000):
    """A world with couriers of every capacity and a day part of the way along."""
    names = list(ids) + [f"c{i:03d}" for i in range(couriers - len(ids))]
    world = {
        "restaurants": [{"restaurant_id": f"r{i}", "location": {"x": 20 + (i * 7) % 40, "y": 20 + (i * 11) % 40},
                         "prep_seconds": 300} for i in range(restaurants)],
        "couriers": [{"courier_id": n, "token": f"tok{i}", "capacity": 1 + i % 4,
                      "location": {"x": 20 + (i * 13) % 40, "y": 20 + (i * 5) % 40}} for i, n in enumerate(names)],
        "customers": [{"customer_id": "u1", "token": "customer-token"}],
        "ops_token": OPS,
    }
    service.ok("POST", "/_test/reset", body=world)
    placed = []
    clock = 0
    for i in range(orders):
        clock += max(1, horizon // max(orders, 1))
        status, data = service.call("POST", "/orders", "customer-token", {
            "restaurant_id": f"r{i % restaurants}", "dropoff": {"x": 20 + (i * 17) % 40, "y": 20 + (i * 3) % 40},
            "price": 2000 + (i * 937) % 9000, "at": clock}, key=True)
        if status == 201:
            placed.append(data["order"]["order_id"])
        if i % 4 == 0:
            service.ok("POST", "/ticks", OPS, {"at": clock}, key=True)
            advance(service, names, clock)
    return names, placed, clock


def advance(service, names, clock):
    """Couriers report the stops that are due, as far as the clock allows."""
    for index, name in enumerate(names):
        courier = service.ok("GET", "/couriers/" + urllib.parse.quote(name, safe=""), OPS)
        if not courier["route"] or (index + clock // 60) % 3:
            continue
        stop = courier["route"][0]
        order = service.ok("GET", "/orders/" + stop["order_id"], OPS)
        if stop["action"] == "pickup" and clock < order["ready_at"]:
            continue
        event = "picked_up" if stop["action"] == "pickup" else "delivered"
        service.ok("POST", f"/couriers/{urllib.parse.quote(name, safe='')}/reports", f"tok{index}",
                   {"event": event, "order_id": stop["order_id"], "at": clock}, key=True)


def tid(page, name):
    quoted = name.replace("\\", "\\\\").replace('"', '\\"')
    return page.locator(f'[data-testid="{quoted}"]')


def rows(page, container):
    return tid(page, container).evaluate("c => [...c.children].map(r => r.dataset.testid)")


def check_day(page, service, status=""):
    """Everything on the page equals what the API says."""
    summary = service.ok("GET", "/summary", OPS)
    for field in ("at", "accepted", "delivered", "value"):
        expect(tid(page, f"summary-{field}")).to_have_text(str(summary[field]))
        expect(tid(page, f"summary-{field}")).to_be_visible()
    couriers = service.ok("GET", "/couriers", OPS)["couriers"]
    expect(tid(page, "couriers").locator(":scope > *")).to_have_count(len(couriers))
    assert rows(page, "couriers") == [f"courier-{c['courier_id']}" for c in couriers]
    shown = tid(page, "couriers").evaluate("""c => [...c.children].map(row => {
        const part = (s) => [...row.querySelectorAll('[data-testid]')]
            .find(e => e.dataset.testid === row.dataset.testid + '-' + s).textContent;
        return [part('status'), part('load'), part('route')];
    })""")
    for courier, (state, load, route) in zip(couriers, shown):
        want = " > ".join(f"{s['action']} {s['order_id']}" for s in courier["route"])
        assert [state, load, route] == [courier["status"], f"{len(courier['order_ids'])}/{courier['capacity']}", want], (
            courier, state, load, route)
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
    for field in ("at", "accepted", "delivered", "value"):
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
            expect(tid(page, "orders-status").locator("option")).to_have_count(5)
            assert tid(page, "orders-status").evaluate("s => [...s.options].map(o => o.value)") == STATUSES
            expect(tid(page, "orders-status")).to_be_hidden()
            tid(page, "console-refresh").click()
            page.wait_for_timeout(200)
            nothing_shown(page)
            no_sideways_scroll(page)
            page.screenshot(path=shots / f"{label}-1-before-open.png", full_page=True)
            ok(f"{label}: nothing is shown before a successful open")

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

            # Idle couriers and empty lists.
            seed(service, 3, 2, 0)
            tid(page, "orders-status").select_option("")
            open_with(page, OPS)
            expect(tid(page, "courier-c000-status")).to_have_text("idle")
            expect(tid(page, "courier-c000-load")).to_have_text("0/1")
            expect(tid(page, "courier-c000-route")).to_have_text("")
            expect(tid(page, "courier-c000-route")).to_be_visible()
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
        browser.close()
    print(f"PASS  {len(done)} console checks, screenshots in {shots}")


if __name__ == "__main__":
    sys.exit(main())
