const {chromium}=require(process.env.PLAYWRIGHT_MODULE||'playwright');
const assert=require('node:assert/strict');

// A day page draws the server's groups, a burst or lookalikes, as a bar in
// the group's colour under each tile, with a count on the first and the
// suggested keeper named. The One per group filter keeps only the keepers.
// On a grouped tile G opens the compare view with the keeper chosen, where
// Enter keeps it and removes the rest; Shift+K does the same without
// looking; Shift+G asks, then keeps every keeper on the day. Each is one
// batch, one undo.
const make=(id,name)=>({id,path:`/archive/2020/2020-01/2020-01-02/${name}`,capturedAt:1577966400+id*100,kind:'image',source:'archive',size:100,status:'unreviewed',favourite:false,revision:0,alternativeCount:0,relatedCount:0,day:'2020-01-02'});
const assets=[1,2,3,4,5,6].map(id=>make(id,`DSC_${id}.JPG`));
const groups=[
  {key:'1',members:[1,2,3],keeper:2,reason:'the sharpest of the 3',burst:true},
  {key:'5',members:[5,6],keeper:5,reason:'the first of the 2',alike:true},
];
const base=(process.env.APP_URL||'http://127.0.0.1:8842').replace(/\/$/,'');

(async()=>{
  const browser=await chromium.launch({channel:'chrome',headless:true});
  const page=await browser.newPage({viewport:{width:1280,height:800},reducedMotion:'reduce'});
  const errors=[],batches=[];
  page.on('pageerror',error=>errors.push(error.message));
  await page.route('**/api/**',route=>{
    const request=route.request(),url=new URL(request.url());
    if(url.pathname==='/api/search')return route.fulfill({json:{assets:[],next:''}});
    if(url.pathname==='/api/stats')return route.fulfill({json:{total:6,calendarDays:1,reviewedDays:0,decisions:0,favourites:0,marked:0,bin:0}});
    if(url.pathname==='/api/streak')return route.fulfill({json:{streak:0,reviewedToday:false,best:0,days:[]}});
    if(url.pathname==='/api/today/01-02')return route.fulfill({json:{md:'01-02',label:'2 January',previous:'01-01',next:'01-03',years:[{day:'2020-01-02',year:2020,files:6,bytes:600,status:'pending',assets,groups}],memories:6,bytes:600}});
    if(url.pathname==='/api/decisions/batch'){const body=request.postDataJSON();batches.push(body);return route.fulfill({json:body.map(change=>({revision:change.expectedRevision+1,previousStatus:'unreviewed',previousFavourite:false}))})}
    if(url.pathname.startsWith('/api/duplicates'))return route.fulfill({json:[]});
    if(url.pathname.startsWith('/api/media/'))return route.fulfill({contentType:'image/svg+xml',body:'<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64"><rect width="64" height="64" fill="#526b52"/></svg>'});
    return route.fulfill({status:404,json:{error:'not mocked'}});
  });
  const wait=async n=>{for(let i=0;i<100&&batches.length<n;i++)await page.waitForTimeout(30);assert.equal(batches.length,n)};
  const tile=id=>page.locator(`.gal figure[data-asset="${id}"]`);
  const tiles=async()=>page.locator('.gal figure').evaluateAll(nodes=>nodes.map(node=>Number(node.dataset.asset)));

  await page.goto(`${base}/on/01-02`);
  await tile(1).waitFor();
  // The grid names the groups.
  assert.deepEqual(await page.locator('.gal figure').evaluateAll(nodes=>nodes.map(node=>[node.dataset.group??'',node.dataset.run??'',!!node.querySelector('.runbar')])),
    [['1','0',true],['1','0',true],['1','0',true],['','',false],['5','1',true],['5','1',true]],'each grouped tile carries its group, colour and bar');
  assert.deepEqual(await page.locator('.gal .b.run').allInnerTexts(),['burst · 3','alike · 2'],'the first tile of a group says how many');
  assert.deepEqual(await page.locator('.gal figure:has(.b.keeper)').evaluateAll(nodes=>nodes.map(node=>Number(node.dataset.asset))),[2,5],'the keeper is named');
  assert.equal(await tile(2).locator('.b.keeper').getAttribute('aria-label'),'Suggested keeper, the sharpest of the 3');
  assert.match(await tile(1).locator('.b.run').getAttribute('title'),/^3 photos taken within seconds: DSC_2\.JPG is the suggested keeper, the sharpest of the 3$/);
  assert.match(await tile(5).locator('.b.run').getAttribute('title'),/^2 photos that look alike: DSC_5\.JPG is the suggested keeper, the first of the 2$/);

  // One per group leaves the keepers and the ungrouped.
  const search=page.getByRole('search');
  const menu=page.getByRole('dialog',{name:'Show only'});
  await search.locator('.filterbtn').click();await menu.waitFor();
  const chip=menu.getByRole('button',{name:/^One per group/});
  assert.equal((await chip.innerText()).replace(/\s+/g,' ').trim(),'One per group 3');
  await chip.click();
  await page.keyboard.press('Escape');
  assert.deepEqual(await tiles(),[2,4,5],'only the keepers and the single photo remain');
  await search.locator('.filterpill').click();
  await tile(1).waitFor();
  assert.deepEqual(await tiles(),[1,2,3,4,5,6]);

  // Shift+G asks first, and Escape is no.
  const keepers=page.locator('.pageacts').getByRole('button',{name:'Keep the 2 suggested keepers'});
  await keepers.waitFor();
  await page.keyboard.press('Shift+G');
  const ask=page.getByRole('dialog',{name:/Keep the suggested keeper of each of the 2 groups\?/});
  await ask.waitFor();
  assert.match(await ask.innerText(),/2 keepers are kept and the other 3 photos go to the Bin/);
  await page.keyboard.press('Escape');
  await ask.waitFor({state:'hidden'});
  // Focus stays on the hidden Cancel button until the dialog's close event
  // lands, which is when the page takes the question down.
  await page.waitForFunction(()=>!document.querySelector('dialog.confirm form'));
  assert.equal(batches.length,0,'no answer, no decisions');

  // G on a grouped tile compares the group with the keeper chosen, and
  // Enter keeps it.
  await page.keyboard.press('ArrowRight');
  await tile(1).and(page.locator('.sel')).waitFor();
  await page.keyboard.press('g');
  const viewer=page.getByRole('dialog',{name:'Photo review',exact:true});
  const compare=page.getByRole('dialog',{name:'Compare nearby photos',exact:true});
  await compare.waitFor();
  assert.equal(await compare.locator('.comparestrip button').count(),3,'the group, not the server\'s search, is compared');
  assert.deepEqual(await compare.locator('.comparestrip small').allInnerTexts(),['Taken within seconds','Keeper · Suggested keeper: the sharpest of the 3','Taken within seconds']);
  assert.equal(await compare.getByRole('button',{name:'Keeper chosen',exact:true}).count(),1,'the suggested keeper is chosen already');
  assert.equal(await page.evaluate(()=>document.activeElement?.textContent),'Keep keeper, remove others↵','Enter is under the keyboard');
  await page.keyboard.press('Enter');
  await wait(1);
  assert.deepEqual(batches[0].map(change=>[change.assetId,change.status]),[[1,'cull'],[2,'keep'],[3,'cull']],'the keeper is kept and the rest removed as one batch');
  await compare.waitFor({state:'hidden'});
  await page.keyboard.press('Escape');
  await viewer.waitFor({state:'hidden'});
  assert.equal(await page.locator('.pageacts').getByRole('button',{name:'Keep the suggested keeper'}).count(),1,'one group is left to settle');

  // Shift+K settles a group without looking, and one undo takes it back.
  await tile(5).focus();
  await page.keyboard.press('ArrowRight');
  await page.keyboard.press('ArrowLeft');
  assert.equal(await tile(5).evaluate(node=>node.classList.contains('sel')),true,'the keyboard is on the fifth tile');
  await page.keyboard.press('Shift+K');
  await wait(2);
  assert.deepEqual(batches[1].map(change=>[change.assetId,change.status]),[[5,'keep'],[6,'cull']]);
  await page.keyboard.press('Meta+z');
  await wait(3);
  assert.deepEqual(batches[2].map(change=>[change.assetId,change.status]),[[5,'unreviewed'],[6,'unreviewed']],'one undo takes the group back');
  // The group is open again once the undo has landed and the page is free.
  await page.locator('.gal figure[data-asset="6"]:not(.culled)').waitFor();
  await page.locator('.pageacts button[aria-label="Keep the suggested keeper"]:enabled').waitFor();

  // Shift+G keeps every keeper still open, after asking.
  await page.keyboard.press('Shift+G');
  const askOne=page.getByRole('dialog',{name:/Keep the suggested keeper of the group\?/});
  await askOne.waitFor();
  assert.equal(await askOne.getByRole('button',{name:/^Keep 1, remove 1/}).count(),1);
  await page.keyboard.press('Enter');
  await wait(4);
  assert.deepEqual(batches[3].map(change=>[change.assetId,change.status]),[[5,'keep'],[6,'cull']]);
  await askOne.waitFor({state:'hidden'});
  assert.equal(await page.locator('.pageacts').getByRole('button',{name:/Keep the/}).count(),0,'nothing is left to settle');
  assert.deepEqual(errors,[]);
  if(process.env.SHOTS)await page.screenshot({path:`${process.env.SHOTS}/day-groups.png`});
  await browser.close();
  console.log('day groups: bars, counts and keepers drawn, one per group filtered, G compares with the keeper chosen and Enter keeps it, Shift+K settles a group, Shift+G asks then settles the day, each one undo');
})().catch(error=>{console.error(error);process.exit(1)});
