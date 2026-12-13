import { chromium } from 'playwright-core'
import { stripTypeScriptTypes } from 'node:module'
import { readFileSync, existsSync, writeFileSync, mkdirSync } from 'node:fs'
import { resolve } from 'node:path'
import { createServer } from 'node:http'
import assert from 'node:assert/strict'

const src = name => readFileSync('web/src/dev/' + name, 'utf8')
const harness = src('harness.tsx')
const fixtures = src('fixtures.ts').replace(/^import type.*$/gm, '').replace(/^export /gm, '').replaceAll('homelander','docs-kit').replaceAll('mhersson','demo-team')
const segment = (a,b) => harness.slice(harness.indexOf(a),harness.indexOf(b))
const init = stripTypeScriptTypes([
  fixtures,
  'const makeBatch = batch',
  segment('const query =', 'const look: Look').replace("api('GET', '/health')", "fetch('/api/health')"),
  segment('const setup = SETUP', 'createRoot(document'),
  segment('function picture(', 'const files: Record'),
].join('\n')).replace(/^export \{\};?$/gm,'')
const root = resolve('web/dist/app')
const origin = 'http://127.0.0.1:5393'
const demo = createServer((req,res) => {
  const path = new URL(req.url, origin).pathname
  let file = resolve(root, '.' + path)
  const types = {js:'text/javascript',css:'text/css',woff2:'font/woff2',png:'image/png',svg:'image/svg+xml',html:'text/html'}
  if (!file.startsWith(root+'/') || !existsSync(file) || !path.includes('.')) file = root+'/index.html'
  res.setHeader('Content-Type', types[file.split('.').pop()] || 'application/octet-stream')
  res.end(readFileSync(file))
})
await new Promise(r=>demo.listen(5393,'127.0.0.1',r))
const browser = await chromium.launch({executablePath:process.env.CHROME_BIN || '/usr/bin/google-chrome'})
const shots = process.env.SHOTS || 'captures'
mkdirSync(shots,{recursive:true})
let failures = [], count = 0
const prelude = [
  'localStorage.setItem("palette",new URLSearchParams(location.search).get("palette")||"copper")',
  'localStorage.setItem("theme",new URLSearchParams(location.search).get("theme")||"dark")',
  '(()=>{'+init + '\n' + [
    'VIEWS[120].body = "Please check the wrapping of long titles in the documentation."',
    'VIEWS[120].issue.trigger = "The issue needs a human to review the checklist."',
    'if(query.has("full"))Object.assign(SETTINGS.defaults,{endpoint_url:"",endpoint_auth_header:"",effort_review:"",effort_strong:"",task_timeout_minutes:"45",task_max_turns:"100",verify_timeout_minutes:"10",ci_timeout_minutes:"30",task_budget_usd:"",daily_budget_usd:"",model_prices:"",runtime:"",ca_bundle_path:"",listen_address:"",skills_path:"",instructions_path:""})',
    'if(query.has("long")){VIEWS[81].title="Layout".repeat(38);BATCHES[2].name="Layout".repeat(38);PROJECTS[0].secret_vars=["DOCS_PREVIEW"]}',
    'if(query.has("nobatch"))for (const b of BATCHES) if(b.status==="draft")b.status="done"',
    'if(query.has("history"))for(let i=0;i<35;i++)ROWS.push({...ROWS.find(r=>r.status==="done"),id:600+i,title:"Readme example "+i})',
    'if(query.has("reject")){const ok=window.fetch;window.fetch=(i,o)=>o?.method==="POST"?Promise.resolve(json({error:"This fixture is read only."},409)):ok(i,o)}',
    'if(query.has("badfilter")){const ok=window.fetch;window.fetch=(i,o)=>String(i).includes("project=missing")?Promise.resolve(json({error:"Unknown project."},400)):ok(i,o)}',
    'if (query.has("unused")) SETTINGS.forge_credentials.push({name:"docs-preview",kind:"token"})',
    'if (query.has("screen")) { const row=ROWS.find(r=>r.id===120); for(const item of [row,VIEWS[120]]) {item.needs="screen";item.issue.failure="No result available."} }',
    'if(query.has("loginerror")){const ok=window.fetch; window.fetch=(i,o)=>String(i).endsWith("/auth/login") ? Promise.resolve(json({error:"Sign in failed."},401)) : ok(i,o)}',
    'if(query.has("error"))window.fetch=async()=>json({error:"The requested record is unavailable."},404)',
    'if(query.has("slow")){const answer=window.fetch;window.fetch=async(...args)=>{await new Promise(r=>setTimeout(r,1400));return answer(...args)}}',
    'if(query.has("lapsed")){const answer=window.fetch;window.fetch=(i,o)=>lapsed && String(i).includes("/api/tasks") ? Promise.resolve(Object.defineProperties(new Response(null),{type:{value:"opaqueredirect"},status:{value:0}})):answer(i,o)}',
    'if(query.has("focusDemo")) { const row=ROWS.find(r=>r.id===41);row.needs_you_since=VIEWS[41].needs_you_since="2026-11-19T20:10:00Z" }',
    'if(query.has("focusDemo")){for(const b of BATCHES)for(const t of b.tasks)if(t.needs_you_since && t.needs_you_since>"2026-11-19T20:10:00Z")t.needs_you_since="2026-11-19T19:00:00Z"}'
  ].join('\n') + '\n})()'
].join(';\n')
const routes = [
  ['/','.needs'], ['/board','.board-group'], ['/status','.board-group'], ['/more','.more-list'], ['/login','.login'],
  ['/new','form.new-task'], ['/batches/new','.pick'], ['/projects','.pitem'], ['/projects/cavu','.envcheck'],
  ['/projects/docs-site','.envcheck'], ['/projects/docs-kit','.envcheck'], ['/settings','.creds'],
  ...[1,2,3,4,'failed'].map(n=>['/setup?setup='+n,'.step.open']),
  ...[29,33,35,36,38,41,42,44,52,54,56,64,67,72,81,92,98,120,121,122].map(n=>['/tasks/'+n,'.task-meta']),
  ...[1,2,3,4,5,6,7,8,9].map(n=>['/batches/'+n,'.task-meta']),
  ['/?empty=1','.empty'], ['/tasks/120?screen=1','.needs'], ['/settings?mode=key','.creds'],
  ...['off','on','denied','unsupported','install-first'].map(p=>['/settings?push='+p,'.notify']),
  ['/board?finished=1&history=1&q=Readme','.board-limit'], ['/board?project=missing&badfilter=1','.board-count[data-error=true]'],
  ['/projects/cavu?long=1','.envcheck'], ['/tasks/81?long=1','.task-meta'], ['/batches/3?long=1','.task-meta'],
  ['/settings?full=1&mode=key','#set-runtime'], ['/settings?full=1','#set-endpoint_url:disabled'],
  ['/tasks/999','.refused'], ['/batches/999','.refused'], ['/settings?error=1','.note.err'], ['/board?slow=1','[aria-busy=true]']
]
async function pass(width,theme,palette,full) {
  const narrow=width<=720
  const context=await browser.newContext({viewport:{width,height:narrow?844:900},serviceWorkers:'block',timezoneId:'UTC',colorScheme:theme})
  const p=await context.newPage()
  p.setDefaultTimeout(3500)
  await p.clock.setFixedTime(new Date('2026-11-19T20:30:00Z'))
  await p.addInitScript({content:prelude})
  await p.route('**/*',route=>{
    const u=new URL(route.request().url())
    if(u.origin!==origin) return route.abort()
    if(u.pathname.startsWith('/api/')) return route.fulfill({status:404,body:''})
    return route.continue()
  })
  let stage=''
  p.on('pageerror',e=>{ if(!stage) console.log('Browser preflight',e.message); failures.push([stage,e.message.slice(0,160)]) })
  const wait=async selector=>p.locator(selector).first().waitFor({state:'attached'})
  const go=async(path,sel='h1')=>{
    await p.goto(origin+path+(path.includes('?')?'&':'?')+'theme='+theme+'&palette='+palette)
    await wait(sel)
    await p.evaluate(()=>document.fonts.ready)
  }
  const thumbs=[]
  const check=async tag=>{
    await p.evaluate(()=>new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(r))))
    const issues=await p.evaluate(()=>[...document.querySelectorAll('body,main,.page,.panes,.dialog,.scrim,.tabbar,.board-row,.pitem,.task-grid,.needs,.set,.acc[open],.step,.batch-list,.page-head,.nav,.field,.new-task,.frow,.pick,.task-meta,.acts')].filter(e=>e.clientWidth>0&&e.scrollWidth>e.clientWidth+2).map(e=>[e.className||e.tagName,e.clientWidth,e.scrollWidth]))
    if(issues.length) failures.push([stage,tag,issues.slice(0,3)])
    count++
    const path=stage.split(' ')[1]
    if ((width===1360||width===390) && ((tag==='layout'&&/full=|history=|long=|badfilter=/.test(path)) || ['no batch available','preselected draft','finished','subscription','endpoint fields','GitHub App','credential picker','keyboard move','refused form','filtered selection','no drafts','model replacement','replacement','project edit'].includes(tag))) {
      const img=await p.screenshot({type:'jpeg',quality:84,caret:'hide'})
      thumbs.push({name:tag==='layout'?path:tag,src:'data:image/jpeg;base64,'+img.toString('base64')})
    }
  }
  const capture=async name=>{
    await p.mouse.move(1,1)
    await check(name)
    await p.screenshot({path:shots+'/'+name+'.png',animations:'disabled',caret:'hide'})
  }
  const test=async(name,fn)=>{
    stage=width+'-'+theme+'-'+palette+' '+name
    try {await fn()} catch(e){failures.push([stage,e.message.split('\n').slice(0,3).join(' ').slice(0,220)])}
  }
  const btn=(name)=>p.getByRole('button',{name,exact:true}).first()
  const click=async name=>btn(name).click()
  const dialog=async(name,shot)=>{
    await click(name)
    await wait('[role=dialog]')
    await check(name)
    if(shot)await capture(shot)
    assert(await p.evaluate(()=>document.querySelector('[role=dialog]').contains(document.activeElement)))
    await p.keyboard.press('Tab')
    assert(await p.evaluate(()=>document.querySelector('[role=dialog]').contains(document.activeElement)))
    await p.keyboard.press('Escape')
    await p.locator('[role=dialog]').waitFor({state:'detached'})
  }
  const openAll=async()=>{
    for(const s of await p.locator('details:not([open]) > summary').elementHandles()) if(await s.isVisible())await s.click()
  }
  await go('/login','.login')
  await p.evaluate(()=>{ if(window.EventSource.name !== 'LiveEventSource')throw Error('Fixtures missing') })
  for(const [path,sel] of routes) {
    await test(path,async()=>{
      await go(path,sel)
      if(path.startsWith('/settings')||path.startsWith('/projects/')||path.startsWith('/tasks/')||path.startsWith('/batches/')) await openAll()
      await check('layout')
    })
  }
  if(full){
    await test('board filtering',async()=>{
      await go('/board','.board-group')
      await p.locator('select[aria-label=Project]').selectOption({label:'cavu'})
      await p.locator('.board-group h2 button').first().click()
      await wait('.board-group [aria-expanded=false]')
      await check('collapse')
      if(narrow)await p.locator('.board-finished').click()
      else {
        await p.locator('.board-checkbox input').click()
        await wait('.board-checkbox input:checked')
      }
      await wait('section[aria-label=done]')
      await check('finished')
    })
    await test('navigation',async()=>{
      await go('/?focusDemo=1','.needs')
      if(width===1360 || width===390)await capture(narrow?'queue-phone':'queue')
      if(!narrow) {
        for(const item of await p.locator('button.pitem').all()){await item.click();await check('review')}
      }
      await p.locator('nav a[href="'+(narrow?'/status':'/board')+'"]').click()
      await wait('.board-group')
      await p.locator('.board-search input').fill('XYZ-not-found')
      await wait('.board-empty')
      await check('empty search')
      await p.locator('.board-search input').fill('')
      await wait('.board-group')
      await p.locator('.batch-toggle').first().click()
      await wait('.batch-tasks a')
      await check('expanded')
    })
    for(const [url,names] of [
      ['/tasks/81',['Add to batch','Cancel task']],
      ['/tasks/120',['Dismiss']],
      ['/batches/1',['Finish here','Cancel batch']],
      ['/batches/2',['Skip this task']],
      ['/batches/3',['Delete batch','Add a task']],
      ['/projects/cavu',['Remove project']],
      ['/settings?unused=1',['Remove']],
      ['/setup?setup=4',['Create the first task']],
      ...(!narrow?[['/projects',['New project']],['/board',['New batch','New task']]]:[])
    ]) for(const name of names) await test(url+' '+name,async()=>{
      await go(url)
      if(narrow && (url.startsWith('/projects/')||url.startsWith('/settings'))) await openAll()
      await dialog(name)
    })
    await test('batch from task',async()=>{
      await go('/tasks/81?nobatch=1','.task-meta')
      await click('Add to batch')
      await wait('.no-drafts')
      await check('no batch available')
      await p.locator('[role=dialog]').getByRole('button',{name:'New batch'}).click()
      await wait('.new-batch .pick input:checked')
      await check('preselected draft')
      await p.keyboard.press('Escape')
    })
    await test('setup choices',async()=>{
      await go('/setup?setup=1','.step.open')
      await p.getByRole('radio',{name:'A subscription'}).click()
      await wait('form input[type=password]')
      await check('subscription')
      await p.getByRole('radio',{name:'A key and an endpoint'}).click()
      await check('endpoint fields')
      await go('/setup?setup=2','.step.open')
      await click('Use a GitHub App instead')
      await wait('input[type=file]')
      await check('GitHub App')
      await go('/setup?setup=3&unused=1','.step.open')
      await check('credential picker')
    })
    await test('held order',async()=>{
      await go('/batches/3','.batch-list')
      await btn('Move task 1').focus()
      await p.keyboard.press('Space')
      await wait('li.held')
      await p.keyboard.press('ArrowDown')
      await check('keyboard move')
      await p.keyboard.press('Escape')
      await p.locator('li.held').waitFor({state:'detached'})
    })
    await test('rejected writes',async()=>{
      for(const url of ['/new?reject=1','/batches/new?reject=1']){
        await go(url,'form')
        await p.locator('form input:not([type])').first().fill('Document the layout')
        if(url.includes('batches'))await p.locator('.pick').first().click()
        await click('Create')
        await wait('.new-task-error')
        await check('refused form')
      }
    })
    await test('session navigation',async()=>{
      await go('/more')
      await click('Sign out')
      await wait('.login')
      await click('Sign in')
      await wait('.needs')
      await go('/no-such-route','.needs')
      assert.equal(new URL(p.url()).pathname,'/')
    })
    await test('sign-in',async()=>{
      await go('/login?loginerror=1')
      assert(await p.locator('#login-name').evaluate(el=>document.activeElement===el))
      await click('Sign in')
      await wait('.login-error')
      await check('login refused')
    })
    await test('upload states',async()=>{
      for(const mode of ['fail','pending']){
        await go('/tasks/44?upload='+mode,'.task-meta')
        await p.locator('input[type=file]:not([capture])').first().setInputFiles({name:'layout.png',mimeType:'image/png',buffer:Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=','base64')})
        await wait(mode==='fail'?'.sect .err':'.tile.up')
        await check(mode)
      }
    })
    await test('draft form',async()=>{
      await go('/new')
      await p.locator('form input[required]').fill('Document the new project view')
      await p.locator('textarea').fill('Add a short walkthrough of the project list and its filters.')
      await p.locator('form input[type=checkbox]').uncheck()
      await check('typed')
      await click('Create')
      await wait('.task-meta')
      assert(new URL(p.url()).pathname==='/tasks/45')
    })
    await test('new batch form',async()=>{
      await go('/batches/new','.pick')
      assert(await btn('Create').isDisabled())
      await p.locator('form input:not([type])').first().fill('Docs layout')
      await p.locator('.pick').first().click()
      assert(await btn('Create').isEnabled())
      await check('selected')
      await p.locator('.drafts input[type=search]').fill('zero-result-example')
      await wait('.pick-none')
      await check('filtered selection')
      assert(await btn('Create').isEnabled())
    })
    await test('empty draft list',async()=>{
      await go('/batches/new','.pick')
      await p.locator('form select').selectOption({label:'docs-site'})
      await wait('.no-drafts')
      await check('no drafts')
    })
    await test('new task dialog',async()=>{
      await go(narrow?'/setup?setup=4':'/?focusDemo=1',narrow?'.step.open':'.needs')
      await click(narrow?'Create the first task':'New task')
      await wait('[role=dialog] form')
      await p.locator('form input[required]').fill('Document the project view')
      await p.locator('[role=dialog] textarea').fill('Show how to check a project and review the results on a phone.')
      await p.locator('form input[type=checkbox]').uncheck()
      if(width===1360)await capture('new-task')
      await p.keyboard.press('Escape')
      await p.locator('[role=dialog]').waitFor({state:'detached'})
    })
    await test('editing',async()=>{
      await go('/tasks/81','.task-meta')
      await click('Edit')
      await p.getByLabel('Title',{exact:true}).fill('Test the docs layout')
      await check('task edits')
      await go('/batches/3','.task-meta')
      await click('Rename')
      await wait('.rename')
      await check('batch edits')
      if(!narrow){
        await go('/projects/cavu?long=1','.phead')
        await click('Edit')
        await click('Remove DOCS_PREVIEW')
        await wait('.secret .gone')
        await click('Add a secret')
        await check('project edit')
      }
    })
    await test('viewer and removal',async()=>{
      await go('/tasks/44','.task-meta')
      await openAll()
      await p.locator('.tile-open').first().click()
      await wait('.viewer')
      await check('image viewer')
      await p.keyboard.press('Escape')
      await p.locator('.tile .x').first().click()
      await wait('[role=dialog]')
      await check('remove')
      await p.keyboard.press('Escape')
    })
    await test('credentials forms',async()=>{
      await go('/settings?unused=1','.creds')
      if(narrow)await openAll()
      await click('Add a credential')
      await check('token')
      await p.getByRole('radio',{name:'A GitHub App'}).click()
      await check('app')
      await click('Cancel')
      await click('Replace')
      await wait('#set-endpoint_credential')
      await check('model replacement')
      await p.locator('.creds').getByRole('button',{name:'Replace'}).last().click()
      await wait('#cred-token')
      await check('replacement')
    })
    await test('access ended',async()=>{
      await go('/board?lapsed=1','.board-group')
      await p.waitForTimeout(650)
      await p.locator('.board-search input').fill('test')
      await p.locator('nav a[href="/projects"]').click()
      await wait('.access-ended')
      await check('banner')
    })
    if(width===1360)await test('secondary',async()=>{
      await go('/batches/1','.batch-list')
      await capture('batch')
    })
  }
  if(thumbs.length){
    const viewer=await context.newPage()
    const sheet=await viewer.evaluate(async({thumbs,narrow})=>{
      const cv=document.createElement('canvas')
      const w=narrow?156:360,h=narrow?338:238,cols=narrow?8:4
      cv.width=cols*(w+4)
      cv.height=Math.ceil(thumbs.length/cols)*(h+26)
      const ctx=cv.getContext('2d')
      ctx.fillStyle='white'
      ctx.font='14px sans-serif'
      ctx.imageSmoothingQuality='high'
      for (const [i,t] of thumbs.entries()){
        const img=new Image()
        img.src=t.src
        await img.decode()
        const x=(i%cols)*(w+4),y=Math.floor(i/cols)*(h+26)
        ctx.fillText(t.name,x+4,y+17,w-8)
        ctx.drawImage(img,x,y+22,w,h)
      }
      return cv.toDataURL('image/jpeg',0.80).split(',')[1]
    },{thumbs,narrow})
    writeFileSync(shots+'/review'+width+'.jpg',Buffer.from(sheet,'base64'))
  }
  await context.close()
  console.log('Checked',width,theme,palette,count,'measurements and',failures.length,'issues so far')
}
try{
  for (const args of [[1360,'dark','copper',true],[390,'light','copper',true],[320,'dark','catppuccin',true],[900,'light','catppuccin',true],[1024,'light','copper',false],[720,'dark','copper',false]]) await pass(...args)
} finally {
  await browser.close()
  demo.close()
  for(const f of failures)console.log('Browser issue',JSON.stringify(f))
  for (const name of ['queue','queue-phone','new-task','batch','review1360','review390']) {
    const path=shots+'/'+name+(name.startsWith('review')?'.jpg':'.png')
    if (existsSync(path)) {
      const data=readFileSync(path).toString('base64')
      console.log('Fixture length',name,data.length)
      for(let i=0;i<data.length;i+=4000)console.log('FixturePNG',name,i,data.slice(i,i+4000))
    }
  }
  writeFileSync(shots+'/report.json',JSON.stringify({count,failures}))
}
if(failures.length) process.exitCode=1
