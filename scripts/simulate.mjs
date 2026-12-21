// Node 22+. Only run against a dedicated synthetic database.
import {createHmac, randomUUID} from "node:crypto";
import {setTimeout as sleep} from "node:timers/promises";
import assert from "node:assert/strict";

const base = process.env.BASE_URL || "http://127.0.0.1:8080";
const secret = process.env.WEBHOOK_SECRET;
assert(secret, "Set WEBHOOK_SECRET");
const paced = process.argv.includes("--paced");
const count = paced ? 300 : 200;
const seconds = paced ? 120 : 10;
const near = {lat: 28.61, lng: 77.21};
const run = randomUUID();
const stats = {run, count, seconds, pings: 0, created: 0, ready: 0, accepted: 0, delivered: 0};
const readyAt = new Map(), winners = new Map(), latencies = [];
const now = () => performance.now();

async function api(path, actor, payload, headers = {}) {
  if (actor) headers.Authorization = "Bearer " + actor.token;
  const body = typeof payload === "string" ? payload : JSON.stringify(payload);
  const res = await fetch(base + "/api" + path, {
    method: body ? "POST" : "GET",
    body, headers: {"Content-Type":"application/json", ...headers},
    signal: AbortSignal.timeout(15000)
  });
  const result = await res.json();
  if (!res.ok) throw Error(path + " " + res.status + " " + JSON.stringify(result));
  return result;
}

async function parallel(items, fn) {
  let i = 0;
  await Promise.all(Array.from({length: 16}, async () => {
    while (i < items.length) {
      const index = i++;
      await fn(items[index], index);
    }
  }));
}

const {riders, customers, restaurants} = await api("/eval/actors", null,
  {riders:100, customers:count, restaurants:10, near, rider_capacity:2});
const riderPath = r => "/riders/" + r.id;
const change = (id, actor, status) => api("/orders/"+id+"/status",actor,{status});

async function move(seq) {
  await parallel(riders, async (r, i) => {
    const angle = i * 2.4 + seq * 0.025;
    const radius = 0.001 + (i % 20) * 0.0004;
    await api(riderPath(r)+"/location", r, {
      lat:near.lat + radius*Math.cos(angle), lng:near.lng + radius*Math.sin(angle), seq
    });
    stats.pings++;
  });
}
await move(0);
const start = now();
const until = ms => sleep(Math.max(0, start + ms - now()));

async function place(c, i) {
  await until(i * seconds * 1000 / count);
  const s = restaurants[i % restaurants.length];
  const o = await api("/orders", c, {restaurant_id:s.id, total:25000,
    dropoff:{lat:near.lat+0.005, lng:near.lng+0.002}}, {"Idempotency-Key": run+"-"+i});
  stats.created++;
  const event = JSON.stringify({id:"evt_"+o.id,type:"payment.succeeded",data:{order_id:o.id, amount:o.total}});
  const stamp = Math.floor(Date.now()/1000);
  const sig = createHmac("sha256",secret).update(stamp+"."+event).digest("hex");
  await api("/payments/webhook",null,event,{"X-Signature":"t="+stamp+",v1="+sig});
  await change(o.id,s,"ACCEPTED");
  readyAt.set(o.id,now());
  await change(o.id,s,"READY");
  stats.ready++;
}

const deliveries = new Map();
async function drive(r) {
  const path = riderPath(r);
  const {offers} = await api(path+"/offers",r);
  const trips = deliveries.get(r.id) || [];
  deliveries.set(r.id,trips);
  assert(trips.length + offers.length <= r.capacity, "capacity exceeded");
  for (const f of offers) {
    assert(readyAt.has(f.order_id), "unexpected order from another run");
    latencies.push(now()-readyAt.get(f.order_id));
    const o = await api(path+"/offers/"+f.offer_id+"/accept",r,{});
    assert.equal(o.id,f.order_id);
    assert.equal(o.rider_id,r.id);
    assert(!winners.has(o.id), "duplicate assignment");
    winners.set(o.id,r.id);
    stats.accepted++;
    await change(o.id,r,"PICKED_UP");
    trips.push({id:o.id,due:now()+5500});
  }
  while (trips.length && trips[0].due <= now()) {
    await change(trips[0].id,r,"DELIVERED");
    trips.shift();
    stats.delivered++;
  }
}

async function poll() {
  let seq = 1, reported = false;
  while (stats.delivered < count) {
    const elapsed = now()-start;
    assert(elapsed < (seconds+60)*1000,"drain timed out: "+JSON.stringify(stats));
    if (!reported && elapsed >= seconds*1000) {
      console.log("At arrival cutoff",JSON.stringify(stats));
      reported = true;
    }
    if (elapsed >= seq*5000) await move(seq++);
    await parallel(riders,drive);
    await until(elapsed + 500);
  }
}
await Promise.all([parallel(customers,place),poll()]);
assert.equal(winners.size,count);
latencies.sort((a,b)=>a-b);
const pct = p => Math.round(latencies[Math.ceil(count*p)-1]);
console.log(JSON.stringify({...stats, elapsedMs:Math.round(now()-start),
  uniqueOrders:winners.size,readyRequestToObservedOfferMs:{p50:pct(.5),p95:pct(.95),p99:pct(.99)}}));
