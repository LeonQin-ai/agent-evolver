#!/usr/bin/env python3
"""Verify daily workflow learning through a native Light Agent chat and PostgreSQL."""

import argparse
import base64
import datetime as dt
import json
import os
from pathlib import Path
import secrets
import socket
import tempfile
import time
from contextlib import contextmanager, nullcontext

from examples.support import control_plane as control
from examples.support.desktop import reserve_port, running_desktop, stage_desktop
from examples.support.light_agent import FINISHED, NativeLightAgent, ScriptedPlanner, running_native


NAME = 'normalize-label'
PATH = f'/v1/workflows/{NAME}'
VALUE = '  Daily REVIEW  '
PROMPT = (f'调用 evolved_workflow 工具，name 为 {NAME}，input 为 {json.dumps(VALUE)}。'
          '请使用工具返回的结果。如果工具尚未发布，告诉我无法运行。')


class WorkflowPlanner(ScriptedPlanner):
    def complete(self, messages):
        with self.lock:
            self.calls += 1
            if self.calls == 1:
                tool, args = 'evolved_workflow', {'name': NAME, 'input': VALUE}
            else:
                tool = 'complete_task'
                receipt = None
                for msg in reversed(messages):
                    text = msg.get('content')
                    if msg.get('role') != 'user' or not isinstance(text, str):
                        continue
                    _, marker, rest = text.rpartition('\n[evolved_workflow] ')
                    if marker and rest.startswith('{'):
                        receipt, _ = json.JSONDecoder().raw_decode(rest)
                        break
                args = {'status': 'complete' if receipt else 'blocked', 'requires_tools': False,
                        'answer': receipt['output'] if receipt else 'The workflow has no successful tool receipt.'}
            return {'choices': [{'message': {'role': 'assistant', 'content': '', 'tool_calls': [{
                'id': f'workflow-{self.calls}', 'type': 'function',
                'function': {'name': tool, 'arguments': json.dumps(args)},
            }]}, 'finish_reason': 'tool_calls'}]}


def chat(light, planner, expected, interactive=False, exclude=None):
    if planner:
        planner.prepare(NAME)
    if interactive:
        print(f'Send in the isolated desktop: {PROMPT}', flush=True)
        task_id = None
    else:
        result = light.request('/v1/chat', {'session': 'workflow-' + secrets.token_hex(5),
            'message': PROMPT, 'stream': False, 'permission_mode': 'auto'})
        task_id = result['id']
    deadline = time.monotonic() + (100 if interactive or planner is None else 30)
    task = None
    while time.monotonic() < deadline:
        if task_id is None:
            for item in light.request('/v1/tasks/journal?limit=100'):
                if item['id'] != exclude and item.get('input') == PROMPT and item.get('status') in FINISHED:
                    task_id = item['id']
                    break
            if task_id is None:
                time.sleep(.15)
                continue
        task = light.request(f'/v1/tasks/{task_id}')
        if task['status'] in FINISHED:
            break
        time.sleep(.08)
    else:
        last = task.get('status') if task else 'not submitted'
        raise TimeoutError(f'Native workflow chat did not finish ({last})')
    steps = [step for step in task.get('steps', []) if step.get('tool') == 'evolved_workflow']
    control.require(steps and any(bool(step['ok']) for step in steps) is expected,
                    f'Unexpected workflow tool outcome in task {task_id} ({task.get("status")}).')
    if expected:
        control.require(task['status'] == 'DONE' and 'daily review' in task['output'],
                        f'Unexpected chat answer in task {task_id} ({task.get("status")}).')
    return {'task_id': task_id, 'tool_succeeded': bool(steps[0]['ok']), 'status': task['status']}


@contextmanager
def demo_runtime(args, work, workspace, settings, planner, env, desktop):
    if desktop is None:
        with running_native(args.light_agent, workspace, work / 'native', settings, planner) as light:
            yield light
        return
    binary, port = desktop
    light = NativeLightAgent(port, planner)
    with running_desktop(binary, light, work, workspace, work / 'profile', settings, env, preserve_model=args.deepseek):
        yield light


def demo(args, work, dsn):
    workspace = work / 'workspace'
    workspace.mkdir()
    desktop = None
    if args.desktop_source:
        with reserve_port() as reservation:
            port = reservation.getsockname()[1]
            desktop = (stage_desktop(args, work, port), port)
    with socket.socket() as reservation:
        reservation.bind(('127.0.0.1', 0))
        control.PORT = reservation.getsockname()[1]
    origin = f'http://127.0.0.1:{control.PORT}'
    operator, training, holdout = (secrets.token_urlsafe(32) for _ in range(3))
    # Reserve enough time for the first chat and optional desktop interaction.
    zone = dt.timezone(dt.timedelta(hours=8))
    lead = 165 if desktop else 125 if args.deepseek else 84
    due = (dt.datetime.now(zone) + dt.timedelta(seconds=lead)).replace(second=0, microsecond=0)
    env = {k: v for k, v in os.environ.items() if not k.upper().startswith(
        ('EVOLVER_', 'EVOLUTION_', 'LIGHT_AGENT_', 'PG', 'COA_', 'WEBVIEW2_', 'OPENAI_', 'ANTHROPIC_', 'LLM_', 'DEEPSEEK_'))}
    desktop_env = {**env, 'LIGHT_AGENT_EVOLVER_WORKFLOW_URL': origin, 'LIGHT_AGENT_EVOLVER_STATUS_URL': origin}
    env.update(DATABASE_URL=dsn, EVOLVER_LISTEN=f'127.0.0.1:{control.PORT}', EVOLUTION_TZ='Asia/Shanghai',
               EVOLUTION_DAILY_AT=due.strftime('%H:%M'), EVOLVER_RELEASE_TOKEN=operator,
               EVOLVER_WORKFLOW_TRAINING_TOKEN=training, EVOLVER_WORKFLOW_HOLDOUT_TOKEN=holdout,
               EVOLVER_RELEASE_SEED=base64.b64encode(secrets.token_bytes(32)).decode('ascii'))
    headers = {'Authorization': f'Bearer {operator}'}
    os.environ['LIGHT_AGENT_EVOLVER_WORKFLOW_URL'] = origin
    planner = None if args.deepseek else WorkflowPlanner()
    if args.deepseek:
        key = os.environ.pop('DEEPSEEK_API_KEY', '')
        control.require(bool(key.strip()), 'DEEPSEEK_API_KEY is required with --deepseek')
        model_settings = nullcontext({'llm.provider': 'openai', 'llm.model': 'deepseek-flash',
            'llm.api_key': key, 'llm.base_url': 'https://api.deepseek.com/v1', 'llm.timeout_ms': 30000})
    else:
        model_settings = planner.serve()
    with control.running_daemon(args.evolver, work, env), model_settings as settings, \
            demo_runtime(args, work, workspace, settings, planner, desktop_env, desktop) as light:
        control.fetch('PUT', PATH, body={'confirm': True}, headers=headers)
        for split, token, words in (('training', training, ('Alpha', 'Mixed CASE', 'Report Six', 'Draft')),
                                    ('holdout', holdout, ('Confirmation', 'New Item', 'Release Twelve', 'Audit'))):
            for index, word in enumerate(words):
                control.fetch('POST', f'/v1/evidence/workflows/{NAME}/{split}', body={
                    'id': f'{split}-{index}', 'input': f'  {word}  ', 'expected': word.lower(),
                }, headers={'Authorization': f'Bearer {token}'}, expected=201)
        before = chat(light, planner, False, bool(desktop))
        print(f'Before {due:%H:%M}: native chat #{before["task_id"]} could not run the workflow.', flush=True)
        deadline = time.monotonic() + 175
        while time.monotonic() < deadline:
            state = control.fetch('GET', PATH)
            if state['active_release']:
                break
            time.sleep(.25)
        else:
            raise TimeoutError('Daily evaluation did not activate the learned workflow')
        release = control.fetch('GET', f'{PATH}/versions/{state["active_release"]}')
        manifest = release['manifest']
        control.require(manifest['challenger_matches'] == manifest['holdout_samples'] == 4 and release['signature'],
                        'Unexpected signed replay result')
        after = chat(light, planner, True, bool(desktop), before['task_id'])
        print(f'After {due:%H:%M}: native chat #{after["task_id"]} ran signed workflow {release["id"][:12]}.', flush=True)
        audit = control.fetch('GET', PATH + '/reviews', headers=headers)
        control.require(audit['events'][0]['action'] == 'promoted', 'Missing automatic publication event')
        if desktop:
            time.sleep(args.show_seconds)
        return {'status': 'passed', 'model': 'deepseek-flash' if args.deepseek else 'local-test-planner',
                'scheduled_at': due.isoformat(), 'before': before, 'after': after,
                'release': release, 'audit': audit}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--evolver', type=Path, required=True)
    parser.add_argument('--light-agent', type=Path, required=True)
    parser.add_argument('--psql', default='psql')
    parser.add_argument('--report', type=Path)
    parser.add_argument('--desktop-source', type=Path, help='stage the Windows desktop using this Light Agent backend source')
    parser.add_argument('--zig', default='zig')
    parser.add_argument('--show-seconds', type=int, default=25)
    parser.add_argument('--deepseek', action='store_true', help='use DeepSeek directly with DEEPSEEK_API_KEY from the environment')
    args = parser.parse_args()
    args.evolver, args.light_agent = args.evolver.resolve(strict=True), args.light_agent.resolve(strict=True)
    if args.desktop_source:
        control.require(os.name == 'nt' and 1 <= args.show_seconds <= 90, 'Desktop capture requires Windows with WebView2.')
        args.desktop_source = args.desktop_source.resolve(strict=True)
    namespace = 'evolver_workflow_demo_' + secrets.token_hex(6)
    dsn, pg = control.database(os.environ.get('EVOLVER_TEST_DATABASE_URL', ''), namespace)
    pg['PGCLIENTENCODING'] = 'UTF8'
    prior_url = os.environ.get('LIGHT_AGENT_EVOLVER_WORKFLOW_URL')
    with tempfile.TemporaryDirectory(prefix='evolver-workflow-demo-', ignore_cleanup_errors=True) as directory:
        control.schema_command(args.psql, pg, f'CREATE SCHEMA {namespace}')
        try:
            report = demo(args, Path(directory), dsn)
        finally:
            if prior_url is None:
                os.environ.pop('LIGHT_AGENT_EVOLVER_WORKFLOW_URL', None)
            else:
                os.environ['LIGHT_AGENT_EVOLVER_WORKFLOW_URL'] = prior_url
            control.schema_command(args.psql, pg, f'DROP SCHEMA {namespace} CASCADE')
    if args.report:
        with args.report.open('x', encoding='utf-8') as output:
            json.dump(report, output, ensure_ascii=False, indent=2)
            output.write('\n')


if __name__ == '__main__':
    main()
