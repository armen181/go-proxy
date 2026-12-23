// Written by GoProxy (Remote PCs): GoProxy's quota in DeepSeek Harness's
// composer bar, next to its own activity and usage. It reads
// goproxy/quota.json next to the page, which GoProxy's DSH gateway serves when
// DSH is opened through GoProxy (Open DSH); opened directly, it says so.
window.__ModuleLoader__.load({id:`goproxy-dsh-quota`,factory:require=>{var module={exports:{}};
var React=require("react");var h=React.createElement;
var SOURCE="goproxy/quota.json";
var NAMES={rolling:"5h",weekly:"7d",monthly:"30d"};
var LONG={rolling:"5-hour window",weekly:"7-day window",monthly:"30-day window"};
var store={data:null,error:false,listeners:[],timer:null};
function emit(){store.listeners.slice().forEach(function(f){try{f()}catch(e){}})}
function load(){
  if(typeof fetch!=="function")return;
  fetch(SOURCE,{credentials:"same-origin",cache:"no-store",headers:{Accept:"application/json"}})
    .then(function(r){if(!r.ok)throw new Error(String(r.status));return r.json()})
    .then(function(d){store.data=(d&&typeof d==="object")?d:null;store.error=!store.data;emit()})
    .catch(function(){store.error=true;emit()});
}
function useQuota(){
  var tick=React.useState(0)[1];
  React.useEffect(function(){
    var f=function(){tick(function(n){return n+1})};
    store.listeners.push(f);
    if(!store.timer){load();store.timer=setInterval(load,60000)}
    return function(){store.listeners=store.listeners.filter(function(x){return x!==f})};
  },[]);
  return store;
}
function num(v){return typeof v==="number"&&isFinite(v)?v:0}
function pct(v){return Math.round(num(v))+"%"}
// Quota colours (the owner's choice): green under 50%, amber 50-68%, red from
// 69% or when the window is full.
function color(p,limited){if(limited||p>=69)return"#d32f2f";if(p>=50)return"#b26a00";return"#2e7d32"}
function when(iso){
  var t=Date.parse(iso||"");if(!isFinite(t))return"";
  var m=Math.round((t-Date.now())/60000);if(m<=0)return"now";
  if(m<60)return"in "+m+" min";
  var hrs=Math.floor(m/60);if(hrs<48)return"in "+hrs+"h "+(m%60)+"m";
  return"on "+new Date(t).toLocaleString([], {weekday:"short",day:"numeric",month:"short",hour:"2-digit",minute:"2-digit"});
}
function meters(d){
  var out=[];var pool=(d&&d.pool)||{};
  ["rolling","weekly","monthly"].forEach(function(k){var m=pool[k];if(m&&typeof m==="object")out.push({key:k,m:m})});
  return out;
}
var pillBase={display:"inline-flex",alignItems:"center",gap:"4px",fontFamily:"inherit",fontSize:"12px",lineHeight:"18px",padding:"0 8px",borderRadius:"999px",border:"none",cursor:"pointer",whiteSpace:"nowrap"};
function Bar(p){
  return h("span",{style:{display:"block",height:"4px",borderRadius:"2px",background:"rgba(127,127,127,.25)",overflow:"hidden",margin:"3px 0 2px"}},
    h("span",{style:{display:"block",height:"100%",width:Math.max(0,Math.min(100,num(p.percent)))+"%",background:color(num(p.percent),p.limited)}}));
}
function Panel(p){
  var d=p.data;var ms=meters(d);var accts=Array.isArray(d.accounts)?d.accounts:[];
  return h("div",{role:"dialog","aria-label":"GoProxy quota",style:{position:"absolute",bottom:"calc(100% + 8px)",left:"0",zIndex:1000,minWidth:"260px",maxWidth:"340px",padding:"12px",borderRadius:"12px",background:"Canvas",color:"CanvasText",border:"1px solid rgba(127,127,127,.3)",boxShadow:"0 8px 24px rgba(0,0,0,.18)",fontSize:"12px",lineHeight:"1.45",textAlign:"left",whiteSpace:"normal"}},
    h("div",{style:{fontWeight:600,marginBottom:"6px"}},"GoProxy quota"),
    ms.length?ms.map(function(x){return h("div",{key:x.key,style:{marginBottom:"6px"}},
      h("div",{style:{display:"flex",justifyContent:"space-between",gap:"8px"}},h("span",null,LONG[x.key]),h("strong",{style:{color:color(num(x.m.percent),x.m.limited)}},x.m.limited?"full":pct(x.m.percent))),
      h(Bar,{percent:x.m.percent,limited:x.m.limited}),
      x.m.resetsAt?h("div",{style:{opacity:.7}},"resets "+when(x.m.resetsAt)):null)}):h("div",{style:{opacity:.7}},"No quota readings yet."),
    accts.length?h("div",{style:{marginTop:"8px",paddingTop:"6px",borderTop:"1px solid rgba(127,127,127,.25)"}},
      accts.map(function(a,i){
        var line=a.benchedUntil?"benched, back "+when(a.benchedUntil)+(a.reason?" ("+a.reason+")":""):(a.state==="rate-limited"?"full":(a.state==="near-limit"?"near its limit":"ok"));
        return h("div",{key:i,style:{display:"flex",justifyContent:"space-between",gap:"8px"}},h("span",null,String(a.name||"account")),h("span",{style:{opacity:.75}},line));
      })):null,
    d.dashboard?h("a",{href:String(d.dashboard),target:"_blank",rel:"noopener noreferrer",style:{display:"inline-block",marginTop:"8px",color:"#4D6BFE"}},"Open the GoProxy dashboard"):null);
}
function GoProxyQuota(){
  var q=useQuota();var st=React.useState(false);var open=st[0],setOpen=st[1];var ref=React.useRef(null);
  React.useEffect(function(){
    if(!open)return;
    function down(e){if(ref.current&&!ref.current.contains(e.target))setOpen(false)}
    function key(e){if(e.key==="Escape")setOpen(false)}
    document.addEventListener("pointerdown",down);document.addEventListener("keydown",key);
    return function(){document.removeEventListener("pointerdown",down);document.removeEventListener("keydown",key)};
  },[open]);
  if(!q.data){
    return h("span",{"data-composer-stat":"goproxy",title:q.error?"Open DSH from GoProxy (Open DSH) to see GoProxy's quota":"Loading GoProxy's quota",style:Object.assign({},pillBase,{cursor:"default",background:"rgba(127,127,127,.12)",opacity:.8})},"GoProxy");
  }
  var ms=meters(q.data).filter(function(x){return x.key!=="monthly"||meters(q.data).length===1});
  // Only the numbers, to save space (the owner's choice): each window's
  // percentage in its own colour; the title says which window is which.
  var label=function(x){return x.m.limited?"full":pct(x.m.percent)};
  var parts=[];
  ms.forEach(function(x,i){
    if(i)parts.push(" · ");
    parts.push(h("span",{"data-goproxy-window":x.key,style:{color:color(num(x.m.percent),x.m.limited),fontWeight:600}},label(x)));
  });
  if(!parts.length)parts.push("GoProxy");
  var title="GoProxy quota"+(ms.length?": "+ms.map(function(x){return NAMES[x.key]+" "+label(x)}).join(", "):"")+" (click for details)";
  return h("span",{ref:ref,style:{position:"relative",display:"inline-flex"}},
    h.apply(null,["button",{type:"button","data-composer-stat":"goproxy","aria-expanded":open,"aria-label":title,title:title,onClick:function(){setOpen(!open)},style:Object.assign({},pillBase,{background:"rgba(127,127,127,.12)",color:"inherit"})}].concat(parts)),
    open?h(Panel,{data:q.data}):null);
}
module.exports={name:"goproxy-dsh-quota",inject:["slots"],apply:function(ctx){
  ctx.slots.inject("conversation.composer.dock",function*(){
    yield ctx.slots.register({name:"conversation.composer.dock",id:"goproxy",order:2},GoProxyQuota);
  });
}};
return module.exports}});
