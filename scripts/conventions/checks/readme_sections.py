"""README keeps its documented sections, in order, with License last."""
from .. import runner

NAME = 'readme-sections'
NAMES = (NAME,)

README_SECTIONS = (
    '## 为什么',
    '## 核心能力',
    '## 快速开始',
    '## 配置',
    '## 已知限制',
    '## 文档导航',
    '## License',
)


def run(ctx):
    path = runner.ROOT / 'README.md'
    lines = path.read_text(encoding='utf-8').splitlines()
    positions = []
    for heading in README_SECTIONS:
        idx = next((i for i, line in enumerate(lines) if line.strip().startswith(heading)), -1)
        positions.append((heading, idx))
    absent = [h for h, i in positions if i < 0]
    if absent:
        runner.fail(NAME, 'README is missing sections: ' + ', '.join(absent), [])
    elif [i for _, i in positions] != sorted(i for _, i in positions):
        runner.fail(NAME, 'README sections are out of the documented order', [])
    elif positions[-1][0] != '## License':
        runner.fail(NAME, 'README must end with the License section', [])
    elif any(line.strip().startswith('## ') for line in lines[positions[-1][1] + 1:]):
        runner.fail(NAME, 'License must be the last section', [])
    else:
        runner.ok(NAME)
