import {spawn} from 'node:child_process';
import {writeFile} from 'node:fs/promises';
import {fileURLToPath} from 'node:url';
import {pause,freePort,createFixtureDir,disposeFixture} from './ui_test_helpers.mjs';
const cwd=fileURLToPath(new URL('../',import.meta.url));
const apiPort=await freePort(),cdpPort=await freePort(),profile=await createFixtureDir(cwd,'ui-chrome-');
let server,chrome,socket;
try{
server=spawn(process.env.S2L_PYTHON_BIN || (process.platform==='win32'?'python':'python3'),['script/ui_fixture.py',String(apiPort)],{cwd,windowsHide:true,stdio:'ignore'});
let serverError;
server.on('error',error=>{serverError=error});
chrome=spawn(process.env.S2L_CHROME_BIN || (process.platform==='win32'?'C:/Program Files/Google/Chrome/Application/chrome.exe':'google-chrome'),['--headless=new','--disable-gpu','--no-first-run',`--remote-debugging-port=${cdpPort}`,`--user-data-dir=${profile}`,'about:blank'],{windowsHide:true,stdio:['ignore','ignore','pipe']});
let chromeLog='',chromeError;
chrome.stderr.on('data',data=>{chromeLog=(chromeLog+data.toString()).slice(-6000)});
chrome.on('error',error=>{chromeError=error});
 let pages;for(let i=0;i<200;i++){if(serverError)throw serverError;if(chromeError||chrome.exitCode!==null)throw Error('browser exited before readiness: '+(chromeError||chrome.exitCode)+' '+chromeLog);try{pages=await(await fetch(`http://127.0.0.1:${cdpPort}/json`)).json();if(pages.length)break}catch{}await pause(150)}
 if(!pages?.length)throw Error('headless browser unavailable after 30s: '+chromeLog);
 for(let i=0;i<60;i++){try{if((await fetch(`http://127.0.0.1:${apiPort}/api/nodes`)).ok)break}catch{}await pause(100)}
 const target=await (await fetch(`http://127.0.0.1:${cdpPort}/json/new?about:blank`,{method:'PUT'})).json();
 socket=new WebSocket(target.webSocketDebuggerUrl);await new Promise((ok,no)=>{socket.onopen=ok;socket.onerror=no});
 let seq=0;const pending=new Map(),errors=[];
 socket.onmessage=e=>{const d=JSON.parse(e.data);if(d.id){const p=pending.get(d.id);if(p){pending.delete(d.id);d.error?p.reject(Error(d.error.message)):p.resolve(d.result)}}else if(d.method==='Runtime.exceptionThrown')errors.push(d.params.exceptionDetails.text)};
 function send(method,params={}){return new Promise((resolve,reject)=>{const id=++seq;pending.set(id,{resolve,reject});socket.send(JSON.stringify({id,method,params}));setTimeout(()=>{if(pending.has(id)){pending.delete(id);reject(Error('CDP timeout '+method))}},10000).unref()})}
 async function evaluate(expression){const r=await send('Runtime.evaluate',{expression,returnByValue:true,awaitPromise:true});if(r.exceptionDetails)throw Error(JSON.stringify(r.exceptionDetails));return r.result.value}
 async function wait(expression){for(let i=0;i<70;i++){if(await evaluate(expression))return;await pause(100)}await writeFile(`${cwd}/tmp/ui-failure.html`,await evaluate('document.documentElement.outerHTML'));await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-failure.png`,Buffer.from(r.data,'base64')));throw Error('UI readiness timeout: '+expression+' BUTTONS='+JSON.stringify(await evaluate('[...document.querySelectorAll("button")].filter(b=>b.offsetParent).map(b=>b.innerText)'))+' ERRORS='+JSON.stringify(errors))}
 async function setLanguage(locale,lang){
  await evaluate(`(()=>{const e=document.querySelector('.language-selector');e.value=${JSON.stringify(locale)};e.dispatchEvent(new Event('change',{bubbles:true}))})()`);
  await wait(`document.documentElement.lang===${JSON.stringify(lang)}`);
  await evaluate(`document.fonts.ready.then(()=>true)`);
 }
 async function showcase(name,height=900,selector=''){
  await wait(`[...document.querySelectorAll('.el-message')].every(e=>!e.getClientRects().length)`);
  await send('Emulation.setDeviceMetricsOverride',{width:1440,height,deviceScaleFactor:1,mobile:false});
  for(const [locale,lang] of [['en','en'],['zh-TW','zh-Hant'],['zh-CN','zh-Hans']]){
   await setLanguage(locale,lang);await pause(450);
   if(selector){await evaluate(`document.querySelector(${JSON.stringify(selector)}).scrollIntoView({block:'start'})`);await pause(150);}
   await checkLayout('showcase '+name+' '+lang);
   await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/showcase-${name}-${lang}.png`,Buffer.from(r.data,'base64')));
  }
  await setLanguage('zh-CN','zh-Hans');
  await send('Emulation.setDeviceMetricsOverride',{width:1440,height:900,deviceScaleFactor:1,mobile:false});
 }
 async function checkLayout(context) {
  const faults=await evaluate(`(()=>{
   const visible=e=>!!e.getClientRects().length&&getComputedStyle(e).visibility!=='hidden';
   const out=[];
   for(const e of document.querySelectorAll('.el-button,.el-form-item__label,.el-radio__label,.el-checkbox__label,.el-tag__content,.el-collapse-item__header,.el-table .cell')) {
    if(!visible(e))continue;
    const r=e.getBoundingClientRect(),style=getComputedStyle(e);
    if(e.scrollWidth>e.clientWidth+2||e.scrollHeight>e.clientHeight+2)out.push({text:e.innerText,kind:'clipped',class:e.className,width:e.clientWidth,scroll:e.scrollWidth,height:e.clientHeight,scrollHeight:e.scrollHeight});
    if(e.classList.contains('cell')&&e.closest('.el-table')&&(style.paddingLeft!=='16px'||style.paddingRight!=='16px'))out.push({kind:'cell-spacing',left:style.paddingLeft,right:style.paddingRight});
    if(e.classList.contains('el-button')&&(r.height<31||parseFloat(style.fontSize)!==14))out.push({text:e.innerText,kind:'nonstandard',height:r.height,font:style.fontSize});
   }
   if(document.documentElement.scrollWidth>innerWidth+2)out.push({kind:'page-overflow',width:innerWidth,scroll:document.documentElement.scrollWidth});
   for(const e of document.querySelectorAll('.el-dialog,.el-message-box,.el-card,.el-dialog__body'))if(visible(e)&&e.scrollWidth>e.clientWidth+2)out.push({kind:'container-overflow',class:e.className,width:e.clientWidth,scroll:e.scrollWidth});
   return out.slice(0,12);
  })()`);
  if(faults.length)throw Error('layout '+context+' '+JSON.stringify(faults));
 }
 await send('Page.enable');await send('Runtime.enable');
 await send('Page.addScriptToEvaluateOnNewDocument',{source:"localStorage.setItem('s2l-language','zh-CN')"});
 const failureFixture=await send('Page.addScriptToEvaluateOnNewDocument',{source:`
  const originalFetch=window.fetch;
  window.mappingListRequests=0;
  window.fetch=(path, options)=>{
   if(String(path)==='/api/nodes')return Promise.resolve(Response.json({error:'node list unavailable'},{status:503}));
   if(String(path)==='/api/mappings')window.mappingListRequests++;
   return originalFetch(path, options);
  };
 `});
 await send('Page.navigate',{url:`http://127.0.0.1:${apiPort}/`});
 await wait(`document.body?.innerText.includes('node list unavailable') && document.body.innerText.includes('account-a')`);
 if(await evaluate('window.mappingListRequests!==0'))throw Error('dashboard fetched a duplicate mapping list');
 await send('Page.removeScriptToEvaluateOnNewDocument',failureFixture);
 const results=[];
 for(const width of [1440,768,390,320]){
  await send('Emulation.setDeviceMetricsOverride',{width,height:900,deviceScaleFactor:1,mobile:width<600});
  await send('Page.navigate',{url:`http://127.0.0.1:${apiPort}/`});
  await wait(`!!document.querySelector('#tab-monitoring') && document.body.innerText.includes('SOCKS A')`);
  if(width===1440)await showcase('overview');
  await evaluate(`window.__nodeFetch=window.fetch;window.__nodeSaves=0;window.__nodeActions=0;window.__nodeBlocked=true;window.fetch=(path,options)=>{
   if(String(path)==='/api/nodes/n')return Promise.resolve(Response.json({id:'n',name:'SOCKS A',addr:'192.0.2.5:1080',username:'fixture-user',password:'fixture-secret'}));
   if(String(path)==='/api/nodes?preview=1')return Promise.resolve(Response.json({fields:['password'],affected:['m'],blocked:window.__nodeBlocked?[{id:'m',name:'account-a',status:'running'}]:[],message:'保存不会重启映射。名称和分组可在线修改；连接参数需在关联映射停止后修改。'}));
   if(String(path)==='/api/nodes'&&options?.method==='POST'){window.__nodeSaves++;return Promise.resolve(Response.json(JSON.parse(options.body)))}
   if(String(path).endsWith('/action'))window.__nodeActions++;
   return window.__nodeFetch(path,options)};
   [...document.querySelectorAll('section')].find(s=>s.querySelector('h2')?.innerText==='出口节点').querySelectorAll('button').forEach((b)=>{if(!window.__nodeOpened&&b.offsetParent&&b.innerText==='编辑'){window.__nodeOpened=true;b.click()}})`);
  await wait(`document.querySelector('.edit-dialog input[type=password]')`);
  await evaluate(`(()=>{const e=document.querySelector('.edit-dialog input[type=password]');e.value='changed-secret';e.dispatchEvent(new Event('input',{bubbles:true}));[...document.querySelectorAll('.edit-dialog button')].find(b=>b.innerText==='保存').click()})()`);
  await wait(`document.querySelector('.edit-dialog .el-alert')?.innerText.includes('account-a')`);
  if(await evaluate(`window.__nodeSaves!==0||window.__nodeActions!==0||document.querySelector('.el-message-box')||document.querySelector('.edit-dialog input[type=password]').value!=='changed-secret'`))throw Error('active node edit saved, stopped a mapping, or lost the form '+width);
  for(const locale of ['en','zh-TW','zh-CN']) {
   await evaluate(`(()=>{const e=document.querySelector('.language-selector');e.value=${JSON.stringify(locale)};e.dispatchEvent(new Event('change',{bubbles:true}))})()`);await pause(100);
   await checkLayout(width+' '+locale+' blocked node edit');
  }
  await evaluate(`window.__nodeBlocked=false;[...document.querySelectorAll('.edit-dialog button')].find(b=>b.innerText==='保存').click()`);
  await wait(`document.querySelector('.el-message-box')?.innerText.includes('保存不会重启映射')`);
  await evaluate(`[...document.querySelectorAll('.el-message-box button')].find(b=>b.innerText==='保存').click()`);
  await wait(`window.__nodeSaves===1&&!document.querySelector('.edit-dialog')?.offsetParent`);
  if(await evaluate(`window.__nodeActions!==0`))throw Error('node save changed mapping lifecycle '+width);
  await evaluate(`window.fetch=window.__nodeFetch;window.__nodeOpened=false`);
  await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && b.innerText==='新建映射').click()`);
  await wait(`!!document.querySelector('.el-dialog input[type=password]')`);
  await evaluate(`(()=>{const p=document.querySelector('.el-dialog input[type=password]');p.value='fixture-password';p.dispatchEvent(new Event('input',{bubbles:true}));})()`);
  await evaluate(`document.querySelector('.mapping-advanced > summary').click()`);
  await evaluate(`(()=>{for(const [label,value] of [['上传上限 Kbit/s','1000'],['下载上限 Kbit/s','2000']]){const item=[...document.querySelectorAll('.edit-dialog .el-form-item')].find(e=>e.querySelector('label')?.innerText===label);const input=item.querySelector('input');input.value=value;input.dispatchEvent(new Event('input',{bubbles:true}));input.dispatchEvent(new Event('change',{bubbles:true}));input.blur()}window.__beforeDNSFetch=window.fetch;window.fetch=(path,options)=>{if(String(path)==='/api/mappings?preview=1')window.__dnsPreview=JSON.parse(options.body);return window.__beforeDNSFetch(path,options)}})()`);
  await pause(100);
  await checkLayout(width+' managed network settings');
  if(width===1440)await showcase('mapping',1200);
  if(await evaluate(`document.querySelector('input[name=dns_doh_url],input[name=dns_tcp_address]')||!document.querySelector('.edit-dialog').innerText.includes('网络参数自动管理')||document.querySelector('.edit-dialog').innerText.includes('TCP 连接上限')`))throw Error('retired network settings remain editable '+width);
  await evaluate(`[...document.querySelectorAll('.el-dialog button')].find(b=>b.innerText==='保存').click()`);
  await wait(`!!document.querySelector('.el-message-box') && document.querySelector('.el-message-box').innerText.includes('变更：')`);
  if(await evaluate(`window.__dnsPreview?.upload_kbps!==1000||window.__dnsPreview?.download_kbps!==2000||['max_connections','mtu','mss','queue_length','dns_mode','dns_doh_url','dns_tcp_address','udp_policy'].some(key=>key in window.__dnsPreview)`))throw Error('bandwidth lost or retired settings submitted '+width);
  await evaluate(`window.fetch=window.__beforeDNSFetch`);
  await pause(650);
  const previewBounds=await evaluate(`(()=>{const r=document.querySelector('.el-message-box').getBoundingClientRect();return {left:r.left,right:r.right,viewport:innerWidth}})()`);
  if(previewBounds.left<0||previewBounds.right>previewBounds.viewport+2)throw Error('configuration preview overflow '+width);
  await evaluate(`[...document.querySelectorAll('.el-message-box button')].find(b=>b.innerText==='返回编辑').click()`);await pause(350);
  await evaluate(`document.querySelector('.el-dialog .el-dialog__headerbtn').click()`);await pause(350);
  await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && b.innerText==='诊断与验收').click()`);
  await wait(`document.querySelector('.el-drawer')?.innerText.includes('8.8.8.8, 1.1.1.1')`);
  if (width === 1440 && !(await evaluate(`[...document.querySelectorAll('.el-drawer button')].find(b=>b.innerText.includes('复制连接参数'))?.disabled`))) {
   throw Error('connection parameters were copyable before setting a dial address');
  }
  await evaluate(`for(const e of document.querySelectorAll('.el-drawer .el-collapse-item__header'))if(['DNS 与客户端路由','接入验收'].includes(e.innerText.trim()))e.click()`);
  await pause(350);
  for(const locale of ['en','zh-TW','zh-CN']) {
   await evaluate(`(()=>{const e=document.querySelector('.language-selector');e.value=${JSON.stringify(locale)};e.dispatchEvent(new Event('change',{bubbles:true}))})()`);await pause(100);
   await checkLayout(width+' '+locale+' client guide');
   if (await evaluate(`[...document.querySelectorAll('.el-drawer .el-descriptions__label')].some(label => label.getBoundingClientRect().width < 80)`)) {
    throw Error('client guide labels are too narrow '+width+' '+locale);
   }
   if(await evaluate(`!document.querySelector('.el-drawer').innerText.includes('usepeerdns')||!document.querySelector('.el-drawer').innerText.includes('NAT-T')`))throw Error('client guide missing DNS or network instructions '+width);
  }
  if (width === 1440 || width === 320) {
   const openTab = (label) => evaluate(`[...document.querySelectorAll('.el-drawer [role="tab"]')].find(e=>e.innerText===${JSON.stringify(label)}).click()`);
   const startPath = () => evaluate(`document.querySelector('.path-diagnostics button[type="submit"]').click()`);
   await openTab('拨号时间线');
   await wait(`document.querySelector('.dial-timeline')?.innerText.includes('PPP 认证失败') && document.querySelector('.dial-timeline').innerText.includes('PPP 已分配对端地址')`);
   await checkLayout(width+' dial timeline');
   await openTab('路径检测');
   await wait(`!!document.querySelector('.path-diagnostics button[type="submit"]:enabled')`);
   await startPath();
   await wait(`document.querySelector('.path-diagnostics').innerText.includes('10.0 Mbps') && document.querySelector('.path-diagnostics').innerText.includes('speed.cloudflare.com')`);
   await evaluate(`document.querySelector('.path-diagnostics .el-select__wrapper').click()`);
   await wait(`[...document.querySelectorAll('.el-select-dropdown__item')].some(e=>e.getClientRects().length&&e.innerText==='映射转发实测')`);
   await evaluate(`[...document.querySelectorAll('.el-select-dropdown__item')].find(e=>e.getClientRects().length&&e.innerText==='映射转发实测').click()`);
   await startPath();
   await wait(`document.querySelector('.path-diagnostics').innerText.includes('映射转发正常')`);
   await checkLayout(width+' paths');
   await openTab('客户端验收');
  }
  await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-client-guide-${width}.png`,Buffer.from(r.data,'base64')));
  await evaluate(`document.querySelector('.el-drawer__close-btn').click()`);await pause(350);
  if (width === 1440) {
   await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && b.innerText==='上下行测速').click()`);
   await wait(`document.querySelector('.path-diagnostics')?.innerText.includes('10.0 Mbps')`);
   await evaluate(`document.querySelector('.el-drawer__close-btn').click()`);
   await wait(`!document.querySelector('.el-drawer')?.getClientRects().length`);
  }
  await evaluate(`window.__batchPosts=0;window.__beforeBatchFetch=window.fetch;window.fetch=(path,options)=>{if(String(path).endsWith('/action')&&options?.method==='POST')window.__batchPosts++;return window.__beforeBatchFetch(path,options)};const button=[...document.querySelectorAll('button')].find(e=>e.innerText==='批量停止当前列表');button.click();button.click()`);
  await wait(`!!document.querySelector('.el-message-box')`);
  await evaluate(`[...document.querySelectorAll('.el-message-box button')].find(e=>e.innerText==='执行').click()`);
  await wait(`!!document.querySelector('.batch-results')&&document.querySelector('.batch-results').innerText.includes('成功')`);
  if(await evaluate(`window.__batchPosts!==1`))throw Error('batch action duplicate or failed '+width);
  await evaluate(`window.fetch=window.__beforeBatchFetch`);
  await evaluate(`document.querySelector('#tab-monitoring').click()`);
  await wait(`document.body.innerText.includes('首次观测') && document.body.innerText.includes('80.0%')`);
  await wait(`document.body.innerText.includes('故障事件与操作记录') && document.body.innerText.includes('节点转发异常 · 处理中')`);
  await wait(`document.querySelector('.runtime-monitor').innerText.includes('最近新增重传段')`);
  if(width===1440){await evaluate(`window.scrollTo(0,0)`);await showcase('monitoring',1100);}
  if(width===1440){
   await evaluate(`window.__monitorFetch=window.fetch;window.__staleMonitor=true;window.fetch=async(path,options)=>{const response=await window.__monitorFetch(path,options);if(path==='/api/status'&&response.ok&&window.__staleMonitor){const data=await response.json();data.collected_at=new Date(Date.now()-60000).toISOString();return Response.json(data)}return response}`);
   await wait(`document.querySelector('.runtime-monitor').innerText.includes('监控采集已超过 30 秒未更新')`);
   await evaluate(`window.__staleMonitor=false`);
   await wait(`!document.querySelector('.runtime-monitor').innerText.includes('监控采集已超过 30 秒未更新')`);
   await evaluate(`window.fetch=window.__monitorFetch`);
  }
  await wait(`[...document.querySelectorAll('button')].some(b=>b.offsetParent && b.innerText.includes('查看连接'))`);
  await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && b.innerText.includes('查看连接')).click()`);
  await wait(`document.querySelector('.connections-dialog')?.innerText.includes('example.com')`);
  await pause(650);
  let connectionBounds=await evaluate(`(()=>{const r=document.querySelector('.connections-dialog').getBoundingClientRect();return {left:r.left,right:r.right,viewport:innerWidth}})()`);
  if(connectionBounds.left<0||connectionBounds.right>connectionBounds.viewport+2)throw Error('connection dialog overflow '+width);
  await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-connections-${width}.png`,Buffer.from(r.data,'base64')));
  await evaluate(`window.__closeRequests=0;window.__beforeFetch=window.fetch;window.fetch=(path,options)=>{if(String(path).endsWith('/connections')&&options?.method==='POST')window.__closeRequests++;return window.__beforeFetch(path,options)};[...document.querySelectorAll('.connections-dialog button')].find(b=>b.innerText==='关闭连接').click()`);
  await wait(`!!document.querySelector('.el-message-box')`);
  await evaluate(`document.querySelector('.connections-dialog .el-dialog__headerbtn').click()`);await pause(350);
  await evaluate(`[...document.querySelectorAll('.el-message-box button')].find(b=>b.classList.contains('el-button--primary')).click()`);await pause(350);
  if(await evaluate(`window.__closeRequests!==0`))throw Error('closed dialog still closed a connection '+width);
  await evaluate(`window.fetch=window.__beforeFetch`);
  await wait(`!!document.querySelector('.operations-panel')?.offsetParent`);
  await evaluate(`[...document.querySelectorAll('.operations-panel .el-collapse-item__header')].find(b=>b.innerText.includes('故障通知')).click()`);await pause(350);
  await evaluate(`window.__notificationPosts=0;window.__beforeFetch=window.fetch;window.fetch=(path,options)=>{if(path==='/api/operations'&&options?.method==='POST'){window.__notificationPosts++;window.__notificationBody=JSON.parse(options.body);return new Promise(resolve=>setTimeout(()=>resolve(Response.json({events:[],incidents:[],enabled:false,configured:false,revision:'fixture-r2'})),450))}return window.__beforeFetch(path,options)};const save=[...document.querySelectorAll('.operations-panel button')].find(b=>b.innerText==='保存通知设置');save.click();save.click()`);
  await pause(650);
  if(await evaluate(`window.__notificationPosts!==1 || window.__notificationBody.revision!=='fixture-r1'`))throw Error('notification save concurrency/revision '+width);
  await evaluate(`window.fetch=window.__beforeFetch`);

  let overflow=await evaluate(`document.documentElement.scrollWidth>innerWidth+2`);if(overflow)throw Error('horizontal overflow '+width);
  await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && b.innerText==='映射转发实测').click()`);
  await wait(`document.querySelector('.path-diagnostics')?.innerText.includes('映射转发正常')`);
  await pause(650);
  await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-mapping-${width}.png`,Buffer.from(r.data,'base64')));
  await evaluate(`document.querySelector('.el-drawer__close-btn').click()`);await pause(350);
  await evaluate(`document.querySelector('#tab-lines').click()`);
  await wait(`[...document.querySelectorAll('button')].some(b=>b.offsetParent && b.innerText==='网络测试')`);
  await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && b.innerText==='网络测试').click()`);
  await wait(`!!document.querySelector('.network-test-dialog')`);
  await evaluate(`[...document.querySelectorAll('.network-test-dialog .el-checkbox')].find(e=>e.innerText.includes('高级检测')).click()`);
  await evaluate(`document.querySelector('.network-test-modes .el-select').click()`);await wait(`[...document.querySelectorAll('.el-select-dropdown__item')].some(e=>e.innerText==='HTTPS')`);await evaluate(`[...document.querySelectorAll('.el-select-dropdown__item')].find(e=>e.innerText==='HTTPS').click()`);
  await evaluate(`[...document.querySelectorAll('.network-test-dialog button')].find(b=>b.innerText==='开始测试').click()`);
  await wait(`document.querySelector('.network-test-dialog').innerText.includes('HTTP 403')`);
  await pause(650);
  await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-network-${width}.png`,Buffer.from(r.data,'base64')));
  const bounds=await evaluate(`(()=>{const r=document.querySelector('.network-test-dialog').getBoundingClientRect();return {left:r.left,right:r.right,viewport:innerWidth}})()`);
  if(bounds.left<0||bounds.right>bounds.viewport+2)throw Error('dialog overflow '+width);
  await evaluate(`document.querySelector('.network-test-modes .el-select').click()`);await wait(`[...document.querySelectorAll('.el-select-dropdown__item')].some(e=>e.innerText==='Google 专项')`);await evaluate(`[...document.querySelectorAll('.el-select-dropdown__item')].find(e=>e.innerText==='Google 专项').click()`);
  await evaluate(`document.querySelector('.network-test-options .el-select').click()`);
  await wait(`[...document.querySelectorAll('.el-select-dropdown__item')].some(e=>e.innerText==='SOCKS B')`);
  await evaluate(`[...document.querySelectorAll('.el-select-dropdown__item')].find(e=>e.innerText==='SOCKS B').click()`);
  await evaluate(`[...document.querySelectorAll('.network-test-dialog button')].find(b=>b.innerText==='开始测试').click()`);
  await wait(`!!document.querySelector('.google-comparison') && document.querySelector('.google-diagnostic').innerText.includes('阶段差异：tls')`);
  if(await evaluate(`document.querySelectorAll('.google-target').length!==24`))throw Error('Google node/mapping results missing targets '+width);
  await evaluate(`(()=>{const rows=[...document.querySelectorAll('.google-target')];for(const row of rows)row.open=true})()`);
  await evaluate(`document.querySelector('.google-tools summary').click()`);
  await evaluate(`(async()=>{const d=await(await fetch('/api/nodes/n/network-test',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({kind:'google'})})).json();d.google[0].node_name='历史正常线路';const dt=new DataTransfer();dt.items.add(new File([JSON.stringify(d)],'google.json',{type:'application/json'}));const input=document.querySelector('.google-diagnostic input[type=file]');input.files=dt.files;input.dispatchEvent(new Event('change',{bubbles:true}));})()`);
  await wait(`document.querySelector('.google-diagnostic').innerText.includes('历史对照：历史正常线路')`);
  const googleBounds=await evaluate(`(()=>{const e=document.querySelector('.network-test-dialog .el-dialog__body');return {width:e.clientWidth,scroll:e.scrollWidth}})()`);
  if(googleBounds.scroll>googleBounds.width+2)throw Error('Google diagnostic overflow '+width+' '+JSON.stringify(await evaluate(`(()=>{const b=document.querySelector('.network-test-dialog .el-dialog__body'),r=b.getBoundingClientRect();return [...b.querySelectorAll('*')].filter(e=>e.getBoundingClientRect().right>r.right+1).slice(0,12).map(e=>({tag:e.tagName,cls:e.className,width:e.clientWidth,scroll:e.scrollWidth}))})()`)));
  await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-google-${width}.png`,Buffer.from(r.data,'base64')));
  for(const locale of ['en','zh-TW','zh-CN']) {
   await evaluate(`(()=>{const e=document.querySelector('.language-selector');e.value=${JSON.stringify(locale)};e.dispatchEvent(new Event('change',{bubbles:true}))})()`);await pause(100);
   await checkLayout(width+' '+locale+' Google dialog');
   await evaluate(`(()=>{const e=document.querySelector('.network-test-summary .el-tag__content');window.__statusText=e.textContent;e.textContent+=' · DNS/TCP/TLS/HTTP'.repeat(3)})()`);
   await checkLayout(width+' '+locale+' multiline status');
   await evaluate(`document.querySelector('.network-test-summary .el-tag__content').textContent=window.__statusText`);
  }
  await evaluate(`document.querySelector('.network-test-dialog .el-dialog__headerbtn').click()`);await pause(350);
  if (width === 1440) {
   await evaluate(`(() => {
    const original = window.fetch;
    let state = {available:true, enabled:false, active:false, protected:false, psk_configured:false};
    window.__ipsecPosts = [];
    window.__restoreIPsecFetch = () => { window.fetch = original; };
    window.fetch = async (path, options) => {
     if (path === '/api/settings') {
      const response = await original(path, options);
      return Response.json({...await response.json(), account_enabled:true, ipsec:state});
     }
     if (path === '/api/settings/ipsec' && options?.method === 'POST') {
      const body = JSON.parse(options.body);
      window.__ipsecPosts.push(body);
      if (body.current_password === 'wrong-password') {
       return Response.json({error:'当前管理密码不正确'}, {status:403});
      }
      state = {...state, enabled:body.enabled, active:body.enabled,
        protected:body.enabled && body.psk !== 'fixture-unprotected', psk_configured:true};
      return Response.json({...state, message:'L2TP/IPsec 已启用'});
     }
     return original(path, options);
    };
   })()`);
  }
  await evaluate(`[...document.querySelectorAll('[role=tab]')].find(e=>e.innerText==='系统设置').click()`);
  await wait(`!!document.querySelector('details[aria-label="远程管理"] > summary')`);
  if (width === 1440) {
   await evaluate(`document.querySelector('details[aria-label="接入与账号"]').open=true`);
   await wait(`!!document.querySelector('.ipsec-switch')?.closest('.el-card').querySelector('button[type=submit]:enabled')`);
   await evaluate(`(() => {
    const input = document.querySelector('input[aria-label="VPN 拨号地址"]');
    input.value = 'vpn.fixture.test';
    input.dispatchEvent(new Event('input', {bubbles:true}));
    input.closest('form').querySelector('button[type="submit"]').click();
   })()`);
   await wait(`[...document.querySelectorAll('.el-message')].some(e=>e.innerText.includes('VPN 拨号地址已保存'))`);
   await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && b.innerText==='诊断与验收').click()`);
   await wait(`document.querySelector('.el-drawer')?.innerText.includes('vpn.fixture.test')`);
   await evaluate(`document.querySelector('.el-drawer__close-btn').click()`);
   await wait(`!document.querySelector('.el-drawer')?.getClientRects().length`);
   const card = 'document.querySelector(".ipsec-switch").closest(".el-card")';
   const statusText = `${card}.querySelector(".el-tag").innerText`;
   const ipsecForm = 'document.querySelector(".ipsec-switch").closest("form")';
   async function saveIPsec(enabled, psk, password, notice) {
    await wait(`!${ipsecForm}.querySelector('button[type="submit"]').disabled`);
    await evaluate(`(() => {
     const card = ${ipsecForm};
     const toggle = card.querySelector('.el-switch');
     if (toggle.classList.contains('is-checked') !== ${enabled}) toggle.click();
     for (const [field, value] of [['new-password', ${JSON.stringify(psk)}], ['current-password', ${JSON.stringify(password)}]]) {
      const input = card.querySelector('input[autocomplete="' + field + '"]');
      input.value = value;
      input.dispatchEvent(new Event('input', {bubbles:true}));
     }
     card.querySelector('button[type="submit"]').click();
    })()`);
    await wait(`[...document.querySelectorAll('.el-message-box button')].some(b=>b.getClientRects().length&&b.innerText==='应用设置')`);
    await evaluate(`[...document.querySelectorAll('.el-message-box button')].find(b=>b.getClientRects().length&&b.innerText==='应用设置').click()`);
    await wait(`[...document.querySelectorAll('.el-message')].some(e=>e.innerText.includes(${JSON.stringify(notice)}))`);
    await wait(`![...document.querySelectorAll('.el-message-box')].some(e=>e.getClientRects().length)`);
   }
   await wait(`${statusText}==='普通 L2TP'`);
   await saveIPsec(true, 'fixture-protected', 'fixture-password', 'IPsec 已启用');
   await wait(`${statusText}==='L2TP/IPsec'`);
   await saveIPsec(false, '', 'wrong-password', '当前管理密码不正确');
   await wait(`${statusText}==='L2TP/IPsec'`);
   await saveIPsec(true, 'fixture-unprotected', 'fixture-password', '实际状态未确认');
   await wait(`${statusText}==='IPsec 状态异常'`);
   await saveIPsec(false, '', 'fixture-password', '普通 L2TP');
   await wait(`${statusText}==='普通 L2TP'`);
   if (await evaluate(`JSON.stringify(window.__ipsecPosts.map(p=>[p.enabled,p.psk,p.current_password]))`) !== JSON.stringify([
    [true,'fixture-protected','fixture-password'], [false,'','wrong-password'],
    [true,'fixture-unprotected','fixture-password'], [false,'','fixture-password'],
   ])) throw Error('IPsec request sequence or credential fields differ');
   await evaluate(`window.__restoreIPsecFetch()`);
  }
  await evaluate(`document.querySelector('details[aria-label="远程管理"] > summary').click()`);
  await wait(`!!document.querySelector('.ppp-management') && [...document.querySelectorAll('.ppp-management input')].some(e=>e.value.includes('51234'))`);
  await evaluate(`(()=>{const card=document.querySelector('.ppp-management');card.querySelector('.el-switch').click();const subnet=card.querySelector('textarea');subnet.value='10.0.101.0/24';subnet.dispatchEvent(new Event('input',{bubbles:true}));[...card.querySelectorAll('button')].find(b=>b.innerText==='填入检测到的面板及 SSH 端口').click()})()`);
  await evaluate(`window.__managementPosts=0;window.__beforeManagementFetch=window.fetch;window.fetch=(path,options)=>{if(path==='/api/settings/ppp-management'&&options?.method==='POST'){window.__managementPosts++;window.__managementBody=JSON.parse(options.body);return new Promise(resolve=>setTimeout(()=>resolve(Response.json({access:window.__managementBody,message:'PPP 管理访问已更新'})),250))}return window.__beforeManagementFetch(path,options)};const b=[...document.querySelectorAll('.ppp-management button')].find(e=>e.innerText==='保存管理例外');b.click();b.click()`);
  await wait(`document.querySelector('.ppp-management').innerText.includes('PPP 管理访问已更新')`);
  if(await evaluate(`window.__managementPosts!==1||!window.__managementBody.enabled||window.__managementBody.destination_ip!=='203.0.113.10'||window.__managementBody.tcp_ports.join(',')!=='38866,51234'||window.__managementBody.source_cidrs[0]!=='10.0.101.0/24'`))throw Error('management save payload/concurrency '+width);
  await evaluate(`window.fetch=window.__beforeManagementFetch`);
  const managementBounds=await evaluate(`(()=>{const e=document.querySelector('.ppp-management');return {width:e.clientWidth,scroll:e.scrollWidth}})()`);if(managementBounds.scroll>managementBounds.width+2)throw Error('management card overflow '+width);
  await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-management-${width}.png`,Buffer.from(r.data,'base64')));
  // Running updates must continue polling while their disclosure is closed.
  await evaluate(`window.__updateReads=0;window.__updateFetch=window.fetch;window.fetch=(path,options)=>{if(path==='/api/settings/update'&&!options?.method){const n=++window.__updateReads;return Promise.resolve(Response.json({available:true,current:{version:n>=3?'v1.3.6':'v1.3.5',revision:'a'.repeat(40),release_notes:{en:'Installed notes','zh-CN':'当前构建说明','zh-TW':'目前建置說明'}},release:{tag:'v1.3.6',commit:'a'.repeat(40),notes:'Release notes'},job:{id:'ui-test',tag:'v1.3.6',status:n>=3?'succeeded':'running',phase:n>=2?'verifying':'building',phases:[{phase:'building',at:new Date().toISOString()}]}}))}return window.__updateFetch(path,options)};document.querySelector('details[aria-label="时间与更新"]').open=true`);
  await wait(`window.__updateReads>=1`);
  await evaluate(`document.querySelector('details[aria-label="时间与更新"]').open=false`);
  await wait(`window.__updateReads>=3 && document.querySelector('.software-update').textContent.includes('更新完成') && document.querySelector('.software-update').textContent.includes('v1.3.6')`);
  await evaluate(`window.fetch=window.__updateFetch`);
  // Backup cleanup must require confirmation and keep the newest listed file.
  await evaluate(`window.__cleanupCalls=0;window.__backupFetch=window.fetch;window.fetch=(path,options)=>{if(path==='/api/backups'&&options?.method==='DELETE'){window.__cleanupCalls++;window.__bulkCleanup=JSON.parse(options.body).bulk;window.__cleanupIDs=JSON.parse(options.body).ids;return Promise.resolve(Response.json({deleted:window.__cleanupIDs.length}))}return window.__backupFetch(path,options)};document.querySelector('details[aria-label="备份与排障"]').open=true`);
  await wait(`[...document.querySelectorAll('button')].some(e=>e.innerText==='清理旧备份'&&!e.disabled)`);
  if(width===1440){
   await wait(`!!document.querySelector('.fault-evidence .fault-report')`);
   await showcase('evidence',900,'.fault-evidence');
  }
  await evaluate(`[...document.querySelectorAll('button')].find(e=>e.innerText==='清理旧备份').click()`);
  await wait(`!!document.querySelector('.el-message-box')`);
  await evaluate(`[...document.querySelectorAll('.el-message-box button')].find(e=>e.getClientRects().length&&e.innerText==='取消').click()`);
  await wait(`[...document.querySelectorAll('.el-message-box')].every(e=>!e.getClientRects().length)`);
  if(await evaluate(`window.__cleanupCalls!==0`))throw Error('backup cleanup ran without confirmation');
  await evaluate(`[...document.querySelectorAll('button')].find(e=>e.innerText==='清理旧备份').click()`);
  await wait(`!!document.querySelector('.el-message-box')`);
  await wait(`[...document.querySelectorAll('.el-message-box')].some(e=>e.getClientRects().length)`);
  await evaluate(`[...document.querySelectorAll('.el-message-box button')].find(e=>e.getClientRects().length&&e.innerText==='删除').click()`);
  await wait(`window.__cleanupCalls===1`);
  if(await evaluate(`!window.__bulkCleanup||JSON.stringify(window.__cleanupIDs)!=='["backup-1-1.json"]'`))throw Error('bulk cleanup did not protect newest and newest nonempty backups');
  if(width===1440){
   await wait(`!document.querySelector(".el-overlay.is-message-box")`);
   await evaluate(`window.__archiveCalls=[];window.fetch=(path,options)=>{
    if(path==='/api/backups/preview')return Promise.resolve(Response.json({changes:[],revision:'now',backup_revision:'old',can_restore:true,archive_required:true}));
    if(path==='/api/backups/restore'){window.__archiveCalls.push(JSON.parse(options.body));return Promise.resolve(Response.json({message:'ok'}))}
    return window.__backupFetch(path,options)
   }`);
   const backupButton=label=>`[...document.querySelectorAll('button')].find(e=>e.getClientRects().length&&!e.disabled&&e.innerText==='${label}')`;
   await wait(backupButton('预览回滚'));
   await evaluate(backupButton('预览回滚')+'.click()');
   await wait(`document.body.innerText.includes('当前配置超出恢复容量')`);
   for(const confirm of [false,true]){
    await evaluate(backupButton('确认恢复此配置')+'.click()');
    await wait(`[...document.querySelectorAll('.el-message-box')].some(e=>e.getClientRects().length&&e.innerText.includes('preserved-'))`);
    await wait(`!!document.querySelector('.el-overlay.is-message-box:not([class*="enter-"]) [aria-label="恢复配置"] .el-message-box__btns')`);
    await evaluate(`[...document.querySelectorAll('[aria-label="恢复配置"] .el-message-box__btns button')].find(e=>e.getClientRects().length&&e.innerText==='${confirm?'恢复':'取消'}').click()`);
    await wait(`!document.querySelector(".el-overlay.is-message-box")`);
    if(!confirm&&await evaluate('window.__archiveCalls.length'))throw Error('restore ran without archive consent');
   }
   await wait('window.__archiveCalls.length===1 && window.__archiveCalls[0].allow_archive===true');
  }
  await evaluate(`window.fetch=window.__backupFetch`);
  // Switching languages must keep an open form and its unsaved values.
  await evaluate(`(()=>{const e=document.querySelector('.ppp-management textarea');e.value='10.0.101.0/24\\n10.0.102.0/24';e.dispatchEvent(new Event('input',{bubbles:true}))})()`);
  for(const [locale,label] of [['en','Server local IPv4'],['zh-TW','伺服器本機 IPv4'],['zh-CN','服务器本机 IPv4']]) {
   await evaluate(`(()=>{const e=document.querySelector('.language-selector');e.value=${JSON.stringify(locale)};e.dispatchEvent(new Event('change',{bubbles:true}))})()`);
   await wait(`document.documentElement.lang===${JSON.stringify({'zh-CN':'zh-Hans','zh-TW':'zh-Hant',en:'en'}[locale])}&&document.querySelector('.ppp-management').innerText.includes(${JSON.stringify(label)})`);
   if(locale==='en'&&!await evaluate(`document.querySelector('.ppp-management .el-alert--success').innerText.includes('Management access updated')`))throw Error('saved status did not translate');
   if(await evaluate(`document.querySelector('.ppp-management textarea').value!=='10.0.101.0/24\\n10.0.102.0/24'`))throw Error('language switch discarded form '+width+' '+locale);
   if(await evaluate(`document.documentElement.scrollWidth>innerWidth+2||(()=>{const e=document.querySelector('.ppp-management');return e.scrollWidth>e.clientWidth+2})()`))throw Error('translated form overflow '+width+' '+locale);
   await evaluate(`document.querySelectorAll('.settings-disclosure').forEach(e=>{e.open=true})`);await pause(250);
   await checkLayout(width+' '+locale+' settings');
   if(await evaluate(`(()=>{const e=document.querySelector('.ssh-password-card .el-input-group');return e && e.getBoundingClientRect().height>34})()`))throw Error('password generation control wrapped '+width+' '+locale);

   if(await evaluate(`document.querySelectorAll('.workspace.el-card,.settings-disclosure[style*="border"]').length>0`))throw Error('nested workspace frame');
   if(width===320)await evaluate(`document.querySelector('.ppp-management').scrollIntoView({block:'start'})`);
   if(width===320)await send('Page.captureScreenshot',{format:'png'}).then(r=>writeFile(`${cwd}/tmp/ui-management-${locale}-${width}.png`,Buffer.from(r.data,'base64')));
  }
  for(const locale of ['en','zh-TW','zh-CN']) {
   await evaluate(`(()=>{const e=document.querySelector('.language-selector');e.value=${JSON.stringify(locale)};e.dispatchEvent(new Event('change',{bubbles:true}))})()`);await pause(100);
   await evaluate(`document.querySelectorAll('[role=tab]')[0].click()`);await pause(150);
   await checkLayout(width+' '+locale+' lines');
   await evaluate(`document.querySelectorAll('.section-head .actions button')[1].click()`);
   await wait(`!!document.querySelector('.edit-dialog')`);await pause(150);
   await checkLayout(width+' '+locale+' mapping form');
   await evaluate(`document.querySelector('.edit-dialog details').open=true`);await pause(100);
   await checkLayout(width+' '+locale+' advanced form');
   await evaluate(`document.querySelector('.edit-dialog .el-dialog__headerbtn').click()`);await pause(250);
   await evaluate(`document.querySelector('#tab-monitoring').click()`);await pause(150);
   await checkLayout(width+' '+locale+' monitoring');
   if(await evaluate(`(()=>{const p=document.querySelector('.workspace').getBoundingClientRect();return [...document.querySelectorAll('.runtime-monitor,.runtime-monitor .el-card,.runtime-monitor .el-table')].some(e=>{if(!e.offsetParent)return false;const r=e.getBoundingClientRect();return r.right>p.right+1||r.left<p.left-1})})()`))throw Error('expanded monitoring exceeds workspace '+width+' '+locale);

   if(width<768){await evaluate(`document.querySelector('.mobile-table-toggle .el-switch').click()`);await pause(150);}
   const horizontal=await evaluate(`(()=>{const e=document.querySelector('.runtime-monitor .el-table .el-scrollbar__wrap');if(!e||e.scrollWidth<=e.clientWidth)return false;e.scrollLeft=80;return e.scrollLeft>0})()`);
   if(!horizontal)throw Error('monitor table cannot scroll horizontally '+width);
   await checkLayout(width+' '+locale+' scrolling tables');
   if(width<768){await evaluate(`document.querySelector('.mobile-table-toggle .el-switch').click()`);await pause(100);}

   await evaluate(`document.querySelector('.hero .el-button').click()`);await wait(`!!document.querySelector('.el-drawer')`);await pause(200);
   await checkLayout(width+' '+locale+' help drawer');
   await evaluate(`document.querySelector('.el-drawer__close-btn').click()`);await pause(250);
  }
  results.push({width,overflow:false,sessions:true,history:true,mappingDiagnostic:true,httpsRestriction:true,incidents:true,connections:true,configurationPreview:true,notificationSaveGuard:true,closedConnectionGuard:true,googleComparison:true,googleSnapshot:true,managementException:true});
 }
 // A new WAN mapping must expose its UDP policy without inheriting SOCKS-only restrictions.
 await send('Page.addScriptToEvaluateOnNewDocument',{source:`
  const wanFetch=window.fetch;
  window.fetch=async(path,options)=>{
   if(String(path)==='/api/mappings?preview=1')window.__wanPreview=JSON.parse(options.body);
   if(String(path)==='/api/mappings' && options?.method==='POST'){
    window.__confirmedPlan=new Headers(options.headers).get('If-Match');
    return Response.json({id:'wan-saved'});
   }
   const response=await wanFetch(path,options);
   if(String(path)==='/api/mappings?preview=1'){
    return Response.json(await response.json(),{headers:{ETag:'"plan-fixture"'}});
   }
   if(String(path)==='/api/nodes' && (!options?.method || options.method==='GET')) {
    const nodes=await response.json();
    // Exercise the interval when the form button exists but nodes are pending.
    await new Promise(resolve=>setTimeout(resolve,800));
    return Response.json([{id:'wan-ui',name:'WAN UI',egress:'wan',wan_interface:'eth0',addr:''},...nodes]);
   }
   return response;
  };
 `});
 await send('Page.navigate',{url:`http://127.0.0.1:${apiPort}/`});
 await wait(`document.body?.innerText.includes('WAN UI') && !![...document.querySelectorAll('button')].find(b=>b.offsetParent && !b.disabled && b.innerText==='新建映射')`);
 await evaluate(`[...document.querySelectorAll('button')].find(b=>b.offsetParent && !b.disabled && b.innerText==='新建映射').click()`);
 await wait(`!!document.querySelector('.edit-dialog input[type=password]')`);
 await evaluate(`(()=>{const p=document.querySelector('.edit-dialog input[type=password]');p.value='wan-fixture-password';p.dispatchEvent(new Event('input',{bubbles:true}));document.querySelector('.mapping-advanced').open=true})()`);
 await wait(`document.querySelector('.edit-dialog').innerText.includes('本机 WAN 默认允许 TCP/UDP')`);
 await checkLayout('WAN mapping advanced settings');
 await evaluate(`[...document.querySelectorAll('.edit-dialog button')].find(b=>b.innerText==='保存').click()`);
 await wait(`!!document.querySelector('.el-message-box')`);
 if(await evaluate(`window.__wanPreview?.node_id!=='wan-ui'||window.__wanPreview?.udp_policy!==''`))throw Error('new WAN mapping did not submit its default UDP policy');
 await evaluate(`document.querySelector('.el-message-box__btns button.el-button--primary').click()`);
 await wait(`window.__confirmedPlan==='"plan-fixture"'`);
 console.log('WAN form: selected interface, default UDP policy and mobile layout passed');
 if(errors.length)throw Error(errors.join('\n'));
 console.log(JSON.stringify({results,consoleErrors:errors}));
} catch (error) {
 console.error(error);
 throw error;
} finally {
 socket?.close();
 await disposeFixture(cwd,profile,[server,chrome]);
}
