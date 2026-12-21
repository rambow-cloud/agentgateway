// Run only against the disposable Compose lab. Creates one unique test organization.
const { chromium, expect } = require('../../ui/node_modules/@playwright/test');
const { readFileSync } = require('node:fs');
const { randomUUID } = require('node:crypto');
const assert = require('node:assert/strict');
const origin = 'http://localhost:4100';
const endpoint = origin + '/api/config/access';

async function test() {
  const password = readFileSync(__dirname + '/.env', 'utf8').match(/^ADMIN_PASSWORD=([0-9a-f]+)$/m)?.[1];
  if (!password) throw new Error('Run init.sh first');
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(12000);
    const api = page.request;
    const get = async () => {
      const result = await api.get(endpoint);
      assert.equal(result.status(), 200);
      return result.json();
    };
    const write = async data => {
      const result = await api.put(endpoint+'?waitForReload=true', {
        headers: {'If-Match': String((await get()).generation)}, data
      });
      assert.equal(result.status(), 200, data.action);
      return result.json();
    };
    await expect.poll(async () => {
      try {
        return (await api.get(endpoint,{maxRedirects:0,timeout:2000})).status();
      } catch {return 0;}
    },{timeout:45000}).toBe(302);
    const login = async (tab, provider) => {
      await tab.goto(origin + '/ui/access/directory');
      await tab.getByText('Sign in with SSO').click();
      const choice = tab.getByText('Log in with '+provider);
      await choice.or(tab.locator('input[name=login]')).first().waitFor();
      if (provider !== 'Email' || await choice.isVisible()) await choice.click();
      const connector = provider === 'Email' ? 'local' : 'directory';
      await tab.waitForURL(url => url.origin === 'http://localhost:5556' &&
        url.pathname === '/dex/auth/'+connector+'/login');
    };
    const employee = process.env.LDAP_TEST_USER;
    assert.equal(!!employee, !!process.env.LDAP_TEST_PASSWORD, 'Set both LDAP_TEST_USER and LDAP_TEST_PASSWORD');
    if (employee) {
      const staff = await browser.newPage();
      await login(staff, 'Company directory');
      await staff.locator('input[name=login]').fill(employee);
      await staff.locator('input[type=password]').fill(process.env.LDAP_TEST_PASSWORD);
      await staff.locator('button[type=submit]').click();
      await expect(staff.getByText('Organizations & access',{exact:true})).toBeVisible();
      const {principal} = await (await staff.request.get(endpoint)).json();
      assert(principal.subject && !principal.platformAdmin);
      await staff.close();
      console.log('Directory login verified without platform privileges');
    }
    await login(page, 'Email');
    await page.locator('input[name=login]').fill('admin@example.test');
    await page.locator('input[type=password]').fill(password);
    await page.locator('button[type=submit]').click();
    await expect(page.getByText('Platform admin',{exact:true})).toBeVisible();
    assert.equal((await get()).principal.platformAdmin, true);
    const organization='lab-'+randomUUID().slice(0,8);
    const user='staff-'+organization;
    const workspace='engineering';
    const allowedModels=['team/fast'];
    await write({action:'saveOrganization',value:{id:organization,name:organization,admins:[],members:[],allowedModels}});
    await write({action:'saveWorkspace',value:{organization,id:workspace,name:'Engineering',allowedModels}});
    await page.reload();
    await page.getByRole('tab',{name:'Users',exact:true}).click();
    const dialog=page.getByRole('dialog');
    const button=(parent,name)=>parent.getByRole('button',{name,exact:true}).click();
    await button(page,'Onboard people');
    await dialog.getByLabel('Organization / workspace').click();
    await page.getByText(organization+' / '+workspace,{exact:true}).last().click();
    await dialog.getByLabel('People',{exact:true}).fill('\tbad\tUnexpected user');
    await button(dialog,'Save');
    await expect(dialog.getByText(/Enter two tab-separated columns/)).toBeVisible();
    await dialog.getByLabel('People',{exact:true}).fill(user+'\tSample User');
    await dialog.getByLabel('Management role').click();
    await page.getByText('Developer',{exact:true}).last().click();
    await dialog.getByLabel('Allowed models').fill('team/fast');
    await page.keyboard.press('Enter');
    await page.keyboard.press('Escape');
    await button(dialog,'Save');
    await expect(dialog).toHaveCount(0);
    await page.getByLabel('Search users').fill(user);
    const row=page.getByRole('row').filter({hasText:user});
    await expect(row).toContainText('Active');
    const scope={organization,workspace,user};
    const {key}=await write({action:'issueKey',scope,name:'smoke'});
    const models=async (status=200)=>{
      const result=await api.get('http://localhost:4000/v1/models',{headers:{Authorization:'Bearer '+key}});
      assert.equal(result.status(),status);
      if(status===200) return (await result.json()).data.map(item=>item.id);
    };
    assert.deepEqual(await models(),allowedModels);
    await button(page,'Refresh');
    await expect(page.getByText('Revision '+(await get()).generation,{exact:true})).toBeVisible();
    for (const action of ['Suspend','Resume','Offboard']) {
      await button(row,action);
      await expect(dialog).toContainText('1 database keys');
      if (action==='Offboard') await dialog.getByLabel('Type the identity subject to confirm').fill(user);
      await button(dialog,action);
      await expect(dialog).toHaveCount(0);
      await expect(row).toContainText(action==='Resume'?'Active':'Suspended');
      if (action==='Offboard') await models(401);
      else assert.deepEqual(await models(),action==='Suspend'?[]:allowedModels);
    }
    const state=await get();
    assert(![...state.keys,...state.bindings].some(v=>v.scope.user===user));
    console.log('OIDC, onboarding, model grants, suspension, resume and revocation passed for '+organization);
  } finally {
    await browser.close();
  }
}
test().catch(err=>{console.error(err.message.split('Call log:')[0]);process.exitCode=1;});
