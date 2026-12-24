import assert from "node:assert/strict";
export const base = process.env.BASE_URL || "http://127.0.0.1:8080";
export async function api(path,actor,body,headers={},expected=200){
  if (actor) headers.Authorization="Bearer "+actor.token;
  const res=await fetch(base+path,{
    method:body?"POST":"GET",
    body:typeof body==="string"?body:JSON.stringify(body ?? undefined),
    headers:{"Content-Type":"application/json",...headers},
    signal:AbortSignal.timeout(90000)
  });
  if(expected===429) assert(Number(res.headers.get("Retry-After"))>0);
  const result=await res.json();
  assert.equal(res.status,expected,path+" returned "+res.status+" "+(result.error?.code||""));
  return result;
}
