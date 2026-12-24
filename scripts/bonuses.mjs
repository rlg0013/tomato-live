// Dedicated synthetic staging only. Use a different longitude for immediate repeats.
import {api,base} from "./api.mjs";
import {createHmac,randomUUID} from "node:crypto";
import {setTimeout as sleep} from "node:timers/promises";
import assert from "node:assert/strict";

const secret=process.env.WEBHOOK_SECRET;
assert(secret);
const near={lat:19,lng:Number(process.env.DEMO_LNG||73)};
const {riders:[r,other],restaurants:[shop],customers:[c,d]}=
  await api("/api/eval/actors",null,{riders:2,restaurants:1,customers:2,near,rider_capacity:2});
const path=v=>"/api/riders/"+v.id;
const ping=(v,offset)=>api(path(v)+"/location",v,{...near,lat:near.lat+offset});
const change=(o,v,status)=>api("/api/orders/"+o.id+"/status",v,{status});
const route=()=>api(path(r)+"/route",r);
const offers=async v=>(await api(path(v)+"/offers",v)).offers;
async function ready(who,offset){
  const o=await api("/api/orders",who,{restaurant_id:shop.id,total:4500,
    dropoff:{...near,lat:near.lat+offset}},{"Idempotency-Key":randomUUID()},201);
  const raw=JSON.stringify({id:randomUUID(),type:"payment.succeeded",data:{order_id:o.id,amount:o.total}});
  const t=Math.floor(Date.now()/1000);
  const mac=createHmac("sha256",secret).update(t+"."+raw).digest("hex");
  await api("/api/payments/webhook",null,raw,{"X-Signature":"t="+t+",v1="+mac});
  await change(o,shop,"ACCEPTED");
  await change(o,shop,"READY");
  return o;
}
async function accept(o,v,expectedRadius=5000){
  for(let i=0;i<35;i++){
    const f=(await offers(v)).find(f=>f.order_id===o.id);
    if(f){
      assert.equal(f.radius_m,expectedRadius);
      return api(path(v)+"/offers/"+f.offer_id+"/accept",v,{});
    }
    await sleep(250);
  }
  assert.fail("missing offer "+o.id);
}
const ask=(o,who)=>api("/api/support/ask",who,{order_id:o.id,question:"Where is my order?"});
async function finish(o,v){
  await change(o,v,"PICKED_UP");
  await change(o,v,"DELIVERED");
}
await ping(r,0);
await ping(other,.002);
const a=await ready(c,.03);
await accept(a,r);
const solo=await ask(a,c);
const b=await ready(d,.031);
await accept(b,r);
const pair=await route();
assert.equal(pair.stops.length,4);
assert.equal(pair.stops[2].order_id,a.id);
assert.equal(pair.stops[3].order_id,b.id);
await api(path(r)+"/route",other,null,{},403);
const updated=await ask(a,c);
assert(updated.event_id!==solo.event_id || updated.eta_seconds!==solo.eta_seconds);
assert.equal(updated.eta_seconds,solo.eta_seconds+90);
assert(!JSON.stringify(updated).includes(b.id));
console.log("Paired",pair,"ETA",solo.eta_seconds,updated.eta_seconds);
await finish(b,r);
assert((await route()).version>pair.version);
const opposite=await ready(d,-.03);
await accept(opposite,other);
assert.equal((await route()).stops.length,2);
console.log("Opposite drop assigned to farther rider despite free slot on nearest");
await finish(opposite,other);
await finish(a,r);
assert.deepEqual((await route()).stops,[]);
await ping(r,.055);
await ping(other,.08);
const surge=await ready(c,.003);
const start=Date.now();
assert.equal((await offers(r)).length,0);
await accept(surge,r,7500);
console.log("No offer at 5 km, nearest at about 6.1 km accepted within 7.5 km after",Date.now()-start,"ms");
await finish(surge,r);

// Allow one window rollover during the demo. Fail on any unexpected error.
for(let i=1;i<=61;i++){
  const res=await fetch(base+"/api/support/ask",{method:"POST",
    headers:{Authorization:"Bearer "+c.token,"Content-Type":"application/json"},
    body:JSON.stringify({order_id:a.id,question:"Where is my order?"}),signal:AbortSignal.timeout(15000)});
  const data=await res.json();
  if(res.status===429){
    assert.equal(data.error.code,"rate_limited");
    assert(Number(res.headers.get("Retry-After"))>0);
    assert.equal((await ask(b,d)).status,"DELIVERED");
    assert.equal((await api("/api/orders/"+a.id,c)).status,"DELIVERED");
    console.log("429, retry in",res.headers.get("Retry-After"),"seconds. Neighbor and separate route OK");
    break;
  }
  assert.equal(res.status,200);
  assert(i<61,"no throttle");
}
