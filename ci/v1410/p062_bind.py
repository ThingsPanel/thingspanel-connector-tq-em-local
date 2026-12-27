#!/usr/bin/env python3
from lab_api import *
admin,tenant=init()
catalog=api('GET','/api/v1/plugin/catalog',admin)
installation=next(e['installation'] for e in catalog if e['id']=='tq-em-local')
assert installation['state']=='enabled','must be enabled'
plugin=api('GET','/api/v1/service/plugin/info',tenant,query={'service_identifier':'tq-em-local'})
plugin_id=plugin.get('id')
assert plugin_id
form=api('GET','/api/v1/service/access/voucher/form',tenant,query={'service_plugin_id':plugin_id})
assert 'em420' in json.dumps(form) and 'em2xx-em3xx' in json.dumps(form)
state={}
model=json.loads((pathlib.Path(__file__).resolve().parents[2]/'examples/thing-model.json').read_text())
shared={"energy_import_kwh":123.5,"energy_export_kwh":7.1,"current_l3_a":2,"voltage_l1_v":230,"voltage_l2_v":231,"voltage_l3_v":229,"frequency_hz":50,"power_factor":0.95}
for task,profile,auth,values in [
    ('P062-legacy','em2xx-em3xx',{"password":"synthetic-legacy-only"},{"power_import_w":180,"power_export_w":500,"power_net_w":-320,"current_l1_a":0,"current_l2_a":1.5}),
    ('P062-em420','em420',{"device":"local","token":"synthetic-modern-only"},{"power_import_w":900,"power_export_w":400,"power_net_w":500,"current_l1_a":1.5,"current_l2_a":0})]:
    cfg={"profile":profile,"scheme":"http","host":"172.31.219.240","port":8080,"interval_seconds":1,"timeout_seconds":10,**auth}
    voucher=json.dumps(cfg,separators=(',',':'))
    name='TP819-LAB-'+task
    access=api('POST','/api/v1/service/access',tenant,{'name':name,'service_plugin_id':plugin_id,'voucher':voucher},headers={'Idempotency-Key':'tp819-lab-'+task+'-access'})
    assert access.get('id')
    records=api('GET','/api/v1/service/access/device/list',tenant,query={'voucher':voucher,'page':1,'page_size':10}).get('list',[])
    assert len(records)==1
    device=records[0]
    protocol=json.loads(device['protocol_config'])
    assert device['device_number']==protocol['device_number']==protocol['remote_id'] and not device.get('is_bind',False)
    assert set(protocol)=={'remote_id','device_number'}
    template=api('POST','/api/v1/device/template',tenant,{'name':name,'description':'Synthetic TQ meter fixture only'})
    if isinstance(template,dict) and template.get('id'):tid=template['id']
    else:
        hits=[x for x in api('GET','/api/v1/device/template',tenant,query={'name':name,'page':1,'page_size':10})['list'] if x.get('name')==name]
        assert len(hits)==1;tid=hits[0]['id']
    for field in model['telemetry']:
        field=dict(field);field['device_template_id']=tid
        api('POST','/api/v1/device/model/telemetry',tenant,field)
    c=api('POST','/api/v1/device_config',tenant,{'name':name+'-config','device_type':'1','protocol_type':'MQTT','device_conn_type':'B','device_template_id':tid})
    assert c.get('id')
    created=api('POST','/api/v1/device/service/access/batch',tenant,{'service_access_id':access['id'],'device_list':[{'device_name':name,'device_number':device['device_number'],'device_config_id':c['id'],'protocol_config':device['protocol_config']}]})
    if isinstance(created,list) and len(created)==1:d=created[0]
    else:
        hits=[x for x in api('GET','/api/v1/device/list',tenant,query={'name':name,'page':1,'page_size':10})['list'] if x.get('name')==name]
        assert len(hits)==1;d=hits[0]
    assert d.get('id')
    state[task]={'voucher':voucher,'device_id':d['id'],'device_number':device['device_number'],'expected':{**shared,**values}}
    print(task,'actual discovery & bind complete')
assert len({v['device_number'] for v in state.values()})==2
assert len({v['device_id'] for v in state.values()})==2
save_private('p062-bound-ids.json',state)
