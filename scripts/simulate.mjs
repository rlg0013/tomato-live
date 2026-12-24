// Node 22+. Only run against a dedicated synthetic database.
import {createHmac, randomUUID} from "node:crypto";
import {setTimeout as sleep} from "node:timers/promises";
import assert from "node:assert/strict";
import {parseArgs} from "node:util";

const base = process.env.BASE_URL || "http://127.0.0.1:8080";
const secret = process.env.WEBHOOK_SECRET;
assert(secret, "Set WEBHOOK_SECRET");
const {values:options}=parseArgs({options:{
  paced:{type:"boolean"},seed:{type:"string",default:"1"},
  concurrency:{type:"string",default:"16"},stagger:{type:"boolean"},
  saturate:{type:"boolean"}
}});
const seed=Number(options.seed), concurrency=Number(options.concurrency);
assert(Number.isInteger(seed)&&seed>=0&&seed<=999);
assert(Number.isInteger(concurrency)&&concurrency>=1&&concurrency<=100);
const paced = options.paced;
const count = paced ? 300 : 200;
const seconds = paced ? 120 : 10;
// Separate consecutive seeds by more than two search radii.
const near = {lat: 26+Math.floor(seed/32)*0.15, lng: 75+(seed%32)*0.15};
const run = randomUUID();
const stats = {run,seed,concurrency,stagger:!!options.stagger,count,seconds,pings:0,created:0,ready:0,accepted:0,delivered:0,
  routeWithdrawals:0,streams:0,supportChecks:0,activeStreams:0,peakStreams:0};
const readyAt = new Map(), winners = new Map(), latencies = [];
const pingLatency=[],streamLag=[],streams=[];
const now = () => performance.now();
console.log("Run",run);

async function api(path, actor, payload, headers = {}) {
  if (actor) headers.Authorization = "Bearer " + actor.token;
  const body = typeof payload === "string" ? payload : JSON.stringify(payload);
  const res = await fetch(base + "/api" + path, {
    method: body ? "POST" : "GET",
    body, headers: {"Content-Type":"application/json", ...headers},
    signal: AbortSignal.timeout(15000)
  });
  const result = await res.json();
  if (res.status===409 && path.endsWith("/accept") && result.error?.code==="route_incompatible") {
    stats.routeWithdrawals++;
    return null;
  }
  if (!res.ok) throw Error(path + " " + res.status + " " + JSON.stringify(result));
  return result;
}

async function parallel(items, fn) {
  let i = 0;
  await Promise.all(Array.from({length: concurrency}, async () => {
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

async function move(r,i,seq) {
    const angle = i * 2.4 + seq * 0.025 + seed;
    const radius = 0.001 + (i % 20) * 0.0004;
    const sent=now();
    await api(riderPath(r)+"/location", r, {
      lat:near.lat + radius*Math.cos(angle), lng:near.lng + radius*Math.sin(angle), seq
    });
    stats.pings++;
    pingLatency.push(now()-sent);
}
await parallel(riders,(r,i)=>move(r,i,0));
const start = now();
const until = ms => sleep(Math.max(0, start + ms - now()));
const finished=new AbortController();
async function ticks(r,i){
  for(let seq=1;!finished.signal.aborted;seq++){
    const due=start+seq*5000+(options.stagger?i*50:0);
    try {await sleep(Math.max(0,due-now()),undefined,{signal:finished.signal});}
    catch(e){if(e.name==="AbortError")return;throw e;}
    await move(r,i,seq);
  }
}

async function follow(id,c){
  const res=await fetch(base+"/api/orders/"+id+"/track",{
    headers:{Authorization:"Bearer "+c.token},signal:AbortSignal.timeout(180000)
  });
  assert.equal(res.status,200);
  stats.activeStreams++;
  stats.peakStreams=Math.max(stats.peakStreams,stats.activeStreams);
  let lastPing,buf="",last=0,terminal=false,pickup=false;
  for await (const chunk of res.body.pipeThrough(new TextDecoderStream())){
    buf+=chunk;
    const frames=buf.split("\n\n");
    buf=frames.pop();
    for(const frame of frames){
      const data=frame.match(/^data: (.+)$/m);
      if(!data)continue;
      const event=JSON.parse(data[1]);
      const cursor=Number(frame.match(/^id: (\d+)$/m)[1]);
      assert(cursor>=last);
      last=cursor;
      if(event.status==="PICKED_UP"){
        // A route refresh can reuse the same GPS fix. Count only new observations.
        if(pickup&&event.observed_at!==lastPing&&event.observed_at&&event.lat!==undefined){
          streamLag.push(Date.now()-Date.parse(event.observed_at));
        }
        lastPing=event.observed_at;
        pickup=true;
      }
      if(event.status==="DELIVERED"){
        assert.equal(event.eta_seconds,null);
        assert.equal(event.lat,undefined);
        terminal=true;
      }
    }
  }
  assert(terminal&&pickup,"stream missing pickup or delivery");
  stats.activeStreams--;
  stats.streams++;
}

async function place(c, i) {
  await until(i * seconds * 1000 / count);
  const s = restaurants[(i+seed) % restaurants.length];
  const o = await api("/orders", c, {restaurant_id:s.id, total:25000,
    dropoff:{lat:near.lat+0.005, lng:near.lng+0.002}}, {"Idempotency-Key": run+"-"+i});
  stats.created++;
  const event = JSON.stringify({id:"evt_"+o.id,type:"payment.succeeded",data:{order_id:o.id, amount:o.total}});
  const stamp = Math.floor(Date.now()/1000);
  const sig = createHmac("sha256",secret).update(stamp+"."+event).digest("hex");
  await api("/payments/webhook",null,event,{"X-Signature":"t="+stamp+",v1="+sig});
  await change(o.id,s,"ACCEPTED");
  if(i%10===0){
    const answer=await api("/support/ask",c,{order_id:o.id,question:"why is it late?"});
    assert.equal(answer.status,"ACCEPTED");
    assert.equal(answer.delay_reason,"UNKNOWN");
    stats.supportChecks++;
  }
  streams.push(follow(o.id,c));
  readyAt.set(o.id,now());
  await change(o.id,s,"READY");
  stats.ready++;
}

const deliveries = new Map();
let holdDeliveries=!!options.saturate;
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
    if(!o) continue; // The worker must reoffer this order before the drain deadline.
    assert.equal(o.id,f.order_id);
    assert.equal(o.rider_id,r.id);
    assert(!winners.has(o.id), "duplicate assignment");
    winners.set(o.id,r.id);
    stats.accepted++;
    if(!holdDeliveries) await change(o.id,r,"PICKED_UP");
    trips.push({id:o.id,due:holdDeliveries?Infinity:now()+5500});
  }
  while (trips.length && trips[0].due <= now()) {
    await change(trips[0].id,r,"DELIVERED");
    trips.shift();
    stats.delivered++;
  }
}

async function poll() {
  while (stats.delivered < count) {
    const elapsed = now()-start;
    assert(elapsed < (seconds+60)*1000,"drain timed out: "+JSON.stringify(stats));
    await parallel(riders,drive);
    if(holdDeliveries&&stats.ready===count&&stats.accepted===200&&stats.delivered===0){
      holdDeliveries=false;
      console.log("Saturated",JSON.stringify({...stats,waiting:count-stats.accepted}));
      // Hold at the restaurant so all 200 slots are tested before riders depart.
      await parallel(riders, async r=>{
        for(const trip of deliveries.get(r.id)){
          await change(trip.id,r,"PICKED_UP");
          trip.due=now()+5500;
        }
      });
    }
    await until(elapsed + 500);
  }
}
const movement=Promise.all(riders.map((r,i)=>ticks(r,i)));
const cutoff=setTimeout(()=>console.log("At requested cutoff",JSON.stringify(stats)),seconds*1000);
await Promise.all([parallel(customers,place),poll()]);
clearTimeout(cutoff);
finished.abort();
await movement;
await Promise.all(streams);
assert.equal(winners.size,count);
assert.equal(stats.streams,count);
function summary(values){
  values.sort((a,b)=>a-b);
  const pct=p=>values.length?Math.round(values[Math.ceil(values.length*p)-1]):null;
  return {n:values.length,p50:pct(.5),p95:pct(.95),p99:pct(.99)};
}
console.log(JSON.stringify({...stats, elapsedMs:Math.round(now()-start),
  uniqueOrders:winners.size,readyRequestToObservedOfferMs:summary(latencies),
  pingMs:summary(pingLatency),observedToStreamMs:summary(streamLag)}));
