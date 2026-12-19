
const $=id=>document.getElementById(id);
const origin=location.origin;
$("heroUrl").textContent=origin+"/v1/random?format=json";
$("copyHeroUrl").onclick=e=>copyText($("heroUrl").textContent,e.target);
$("heroRandom").onclick=()=>loadPreview();
$("downloadBtn").onclick=()=>{if(previewUrl)window.open(previewUrl,"_blank");};
$("headSearch").addEventListener("keydown",e=>{if(e.key==="Enter")location.href="/tags?q="+encodeURIComponent(e.target.value.trim());});
$("ex1").textContent=`<img src="${origin}/random" alt="随机图片">`;
$("ex2").textContent=`curl "${origin}/v1/random?orientation=landscape&format=json"`;
$("ex3").textContent=`const r = await fetch("${origin}/api/scenery?format=json");\nconst img = await r.json();\nconsole.log(img.url, img.width, img.height);`;
async function copyText(text,btn){
  try{await navigator.clipboard.writeText(text);}
  catch(e){const ta=document.createElement("textarea");ta.value=text;document.body.appendChild(ta);
    ta.select();document.execCommand("copy");ta.remove();}
  if(btn){btn.textContent="已复制";setTimeout(()=>btn.textContent="复制",1200);}
}
document.querySelectorAll("[data-copy]").forEach(b=>b.onclick=()=>
  copyText(b.parentElement.querySelector("code").textContent,b));

const esc=s=>String(s).replace(/[&<>"']/g,c=>({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));
function linkRow(name,path,sub){
  const url=origin+path;
  return `<div class="apilink"><span class="lname">${esc(name)}${sub?`<small>${esc(sub)}</small>`:""}</span>`+
    `<a href="${esc(url)}" target="_blank" rel="noopener">${esc(url)}</a>`+
    `<button data-copy-url="${esc(url)}">复制</button></div>`;
}
function renderStaticLinks(){
  $("randomLinks").innerHTML=[
    ["随机图片","/api/random","按设备自适应横竖屏"],
    ["随机图片","/random","同上"],
    ["横屏随机","/pc",""],
    ["竖屏随机","/mobile",""],
    ["随机信息 JSON","/api/random?format=json","返回元数据不出图"],
  ].map(([n,p,s])=>linkRow(n,p,s)).join("");
  $("dataLinks").innerHTML=[
    ["全部标签","/v1/tags",""],
    ["顶层分类","/v1/categories",""],
    ["精选标签","/v1/featured-tags?limit=20",""],
    ["图集列表","/v1/galleries?limit=20&offset=0",""],
    ["随机图集","/v1/gallery/random",""],
    ["站点统计","/v1/site-config",""],
  ].map(([n,p,s])=>linkRow(n,p,s)).join("");
}
function renderTagLinks(tags,total){
  if(!tags.length){$("tagLinks").innerHTML='<div class="apilink"><span class="muted">暂无标签，图片放进文件夹后自动生成</span></div>';return;}
  $("tagLinks").innerHTML=tags.slice(0,30).map(t=>
    linkRow(t.name,"/api/"+encodeURIComponent(t.slug||t.name),t.count+" 张")).join("");
  $("tagLinksNote").innerHTML=total>30
    ?`只列热门前 30 个标签（共 ${total} 个），全部标签见 <a href="/tags">标签页</a>，任意标签都可拼 ${esc(origin)}/api/标签后缀`:"";
}
renderStaticLinks();
document.addEventListener("click",e=>{
  const b=e.target.closest("[data-copy-url]");
  if(b)copyText(b.dataset.copyUrl,b);
});

let currentTag="";let previewUrl="";
async function loadPreview(){
  const p=new URLSearchParams({format:"json"});
  const o=$("orientation").value; if(o)p.set("orientation",o);
  const t=$("tagInput").value.trim(); if(t)p.set("tag",t);
  if(currentTag)p.set("tag",currentTag);
  const t0=performance.now();
  try{
    const r=await fetch("/v1/random?"+p);
    $("respMs").textContent=Math.round(performance.now()-t0);
    if(!r.ok)throw new Error(r.status);
    const img=await r.json();
    previewUrl=img.url;$("previewImg").src=img.url;
    document.querySelector(".hero2").style.setProperty("--hero-img",`url("${img.url}")`);
    $("previewImg").onclick=()=>window.open(img.url,"_blank");
    $("previewMeta").textContent=`${img.width}×${img.height}`+(img.tags.length?" · "+img.tags.join(", "):" · 无标签");
  }catch(e){$("previewMeta").textContent="暂无符合条件的图片";}
}
$("refreshBtn").onclick=loadPreview;
$("refreshBtnTop").onclick=loadPreview;
$("copyPreviewBtn").onclick=e=>{if(previewUrl)copyText(previewUrl,e.target);};
$("orientation").onchange=loadPreview;
$("tagInput").onchange=loadPreview;

async function init(){
  const cfg=await (await fetch("/v1/site-config")).json();
  document.title=cfg.name;$("siteName").textContent=cfg.name;
  if(cfg.needs_setup)$("setupBanner").classList.add("show");
  if(cfg.announcement){$("notice").textContent=cfg.announcement;$("notice").style.display="block";}
  const s=cfg.stats;
  $("stats").innerHTML=[["图片",s.images],["文件夹图集",s.galleries],["顶层分类",s.categories],["标签",s.tags]]
    .map(([k,v],i)=>`<div class="stat"><span class="sicon">${["▦","⚡","⬡","🛡"][i]}</span><div><b>${v}</b><span>${k}</span></div></div>`).join("");
  const hot=await (await fetch("/v1/featured-tags?limit=12")).json();
  $("hotTags").innerHTML=hot.tags.map(t=>
    `<span class="chip" data-hot-tag="${esc(t.name)}">${esc(t.name)} <small>${t.count}</small></span>`).join("")||'<span class="muted">暂无标签</span>';
  document.querySelectorAll("[data-hot-tag]").forEach(el=>el.onclick=()=>{
    currentTag=currentTag===el.dataset.hotTag?"":el.dataset.hotTag;
    $("tagInput").value=currentTag;loadPreview();
  });
  const ft=await (await fetch("/v1/featured-tags?limit=30")).json();
  $("featuredTags").innerHTML=ft.tags.map(t=>
    `<span class="chip" data-tag="${esc(t.name)}">${esc(t.name)} <small>${t.count}</small></span>`).join("")||'<span class="muted">暂无标签</span>';
  document.querySelectorAll("[data-tag]").forEach(el=>el.onclick=()=>{
    currentTag=el.dataset.tag;$("tagInput").value=currentTag;loadPreview();
  });
  renderTagLinks(ft.tags,s.tags);
  const cards=ft.tags.slice(0,4);
  $("tagCards").innerHTML=cards.map(t=>`<div class="tag-card" data-card-tag="${esc(t.name)}">
    <img alt="${esc(t.name)}" loading="lazy"><div class="tlabel"><span>${esc(t.name)}</span><small>${t.count} 张</small></div></div>`).join("");
  document.querySelectorAll("[data-card-tag]").forEach(el=>el.onclick=()=>{
    currentTag=el.dataset.cardTag;$("tagInput").value=currentTag;loadPreview();
    window.scrollTo({top:0,behavior:"smooth"});});
  cards.forEach(async(t,i)=>{
    try{const pv=await (await fetch("/v1/tag/"+encodeURIComponent(t.name)+"/preview")).json();
      const first=(pv.images||pv.preview||[])[0];
      const url=first&&(first.url||(first.id?"/v1/image/"+first.id:""));
      if(url)document.querySelectorAll("#tagCards img")[i].src=url;}catch(e){}
  });
  if(ft.tags.length)$("ex3").textContent=
    `const r = await fetch("${origin}/api/${encodeURIComponent(ft.tags[0].slug||ft.tags[0].name)}?format=json");\nconst img = await r.json();\nconsole.log(img.url, img.width, img.height);`;
  loadPreview();
}
init();

$("feedbackLink").onclick=e=>{e.preventDefault();$("feedbackModal").classList.add("open");};
$("fbClose").onclick=()=>$("feedbackModal").classList.remove("open");
$("feedbackModal").onclick=e=>{if(e.target.id==="feedbackModal")e.target.classList.remove("open");};
$("fbSubmit").onclick=async()=>{
  const message=$("fbMessage").value.trim();
  if(!message){$("fbTip").textContent="请填写内容";return;}
  const r=await fetch("/v1/feedback",{method:"POST",headers:{"Content-Type":"application/json"},
    body:JSON.stringify({name:$("fbName").value,contact:$("fbContact").value,message})});
  $("fbTip").textContent=r.ok?"已提交，谢谢！":"提交失败";
  if(r.ok)setTimeout(()=>$("feedbackModal").classList.remove("open"),800);
};
