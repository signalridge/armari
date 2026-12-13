"""Generate queries_multi_term.json: 2-3 token Japanese / Chinese queries that contain at
least one glossary term (internal/domain/search/cjkterms.tsv) plus a modifier.

Gold is built the same way as the single-term set: a paper (84 manifest papers plus the
distractors) is relevant when its TITLE matches the regex of EVERY English concept in the
query (term regex AND modifier regex), so gold is incomplete and recall is a lower bound.
Pairs with no gold or more than 40 gold papers are skipped. Modifiers are mostly
words that are not glossary entries (a few are glossary entries, e.g. エージェント);
`fresh` marks queries whose glossary term was not one of the 39 single-term queries
(the glossary was written after that list, so non-fresh terms are the least independent).
"""
import json
import re
from pathlib import Path

R = str(Path(__file__).resolve().parent) + '/'
man = json.load(open(R + 'manifest.json'))['papers']
dis = json.load(open(R + 'distractors.json'))['papers']
papers = [(p['id'], p['title']) for p in man] + [(p['id'], p['title']) for p in dis]
x5 = {q['query'] for q in json.load(open(R + 'queries_single_term.json'))['queries']}

# (ja query, zh query, term regex, modifier regex); glossary term first, modifier after.
T = [
("強化学習 エージェント", "强化学习 智能体", r"reinforcement learning", r"agent"),
("強化学習 ロボット制御", "强化学习 机器人控制", r"reinforcement learning", r"robot|control"),
("強化学習 方策最適化", "强化学习 策略优化", r"reinforcement learning", r"polic"),
("深層強化学習 ゲーム", "深度强化学习 游戏", r"reinforcement learning", r"game|atari|go\b"),
("拡散モデル 動画生成", "扩散模型 视频生成", r"diffusion", r"video"),
("拡散モデル 高速化", "扩散模型 加速", r"diffusion", r"fast|accelerat|efficien|distill"),
("拡散モデル 画像編集", "扩散模型 图像编辑", r"diffusion", r"edit"),
("拡散モデル 3D生成", "扩散模型 三维生成", r"diffusion", r"3d|three-dimensional"),
("知識蒸留 言語モデル", "知识蒸馏 语言模型", r"distill", r"language model|\bLLMs?\b"),
("知識蒸留 画像", "知识蒸馏 图像", r"distill", r"image|visual|vision"),
("大規模言語モデル 評価", "大语言模型 评估", r"large language model|\bLLMs?\b", r"evaluat|benchmark"),
("大規模言語モデル 推論", "大语言模型 推理", r"large language model|\bLLMs?\b", r"reasoning"),
("大規模言語モデル 安全性", "大语言模型 安全", r"large language model|\bLLMs?\b", r"safe|jailbreak|alignment"),
("大規模言語モデル 圧縮", "大语言模型 压缩", r"large language model|\bLLMs?\b", r"compress|quantiz|prun|sparsity"),
("大規模言語モデル エージェント", "大语言模型 智能体", r"large language model|\bLLMs?\b", r"agent"),
("検索拡張生成 評価", "检索增强生成 评估", r"retrieval[- ]augmented|\bRAG\b", r"evaluat|benchmark"),
("検索拡張生成 長文脈", "检索增强生成 长上下文", r"retrieval[- ]augmented|\bRAG\b", r"long[- ]context|long document"),
("マルチモーダル 大規模言語モデル", "多模态 大语言模型", r"multi-?modal", r"large language model|\bLLMs?\b"),
("マルチモーダル 推論", "多模态 推理", r"multi-?modal", r"reasoning"),
("グラフニューラルネットワーク 推薦", "图神经网络 推荐", r"graph neural|\bGNNs?\b|graph convolution", r"recommend"),
("グラフニューラルネットワーク 異常検知", "图神经网络 异常检测", r"graph neural|\bGNNs?\b|graph convolution", r"anomaly"),
("連合学習 プライバシー", "联邦学习 隐私", r"federated", r"privacy|private"),
("連合学習 攻撃", "联邦学习 攻击", r"federated", r"attack|poison|backdoor"),
("敵対的攻撃 防御", "对抗攻击 防御", r"adversarial", r"defen[cs]e|robust"),
("物体検出 トランスフォーマー", "目标检测 变换器", r"object detection|detector", r"transformer|DETR"),
("物体検出 自動運転", "目标检测 自动驾驶", r"object detection|detector", r"driving|autonomous|vehicle"),
("セグメンテーション 医用画像", "图像分割 医学图像", r"segmentation", r"medical|clinical|ct\b|mri"),
("音声認識 多言語", "语音识别 多语言", r"speech recognition|\bASR\b", r"multilingual|cross-lingual"),
("対照学習 グラフ", "对比学习 图", r"contrastive", r"graph"),
("対照学習 推薦", "对比学习 推荐", r"contrastive", r"recommend"),
("自己教師あり学習 画像", "自监督学习 图像", r"self-supervised", r"image|visual|vision"),
("自己教師あり学習 音声", "自监督学习 语音", r"self-supervised", r"speech|audio"),
("転移学習 医用画像", "迁移学习 医学图像", r"transfer learning", r"medical|clinical"),
("ファインチューニング 効率化", "微调 高效", r"fine-?tun", r"efficient|parameter-efficient|lora|low-rank"),
("事前学習 データ", "预训练 数据", r"pre-?train", r"data"),
("量子化 言語モデル", "量化 语言模型", r"quantiz", r"language model|\bLLMs?\b"),
("量子化 拡散モデル", "量化 扩散模型", r"quantiz", r"diffusion"),
("混合エキスパート 言語モデル", "混合专家 语言模型", r"mixture[- ]of[- ]experts|\bMoE\b", r"language model|\bLLMs?\b"),
("状態空間モデル 長系列", "状态空间模型 长序列", r"state space|mamba", r"long|sequence"),
("コード生成 評価", "代码生成 评估", r"code generation|code", r"evaluat|benchmark"),
("説明可能性 画像", "可解释性 图像", r"interpretab|explainab|explanation", r"image|vision|visual"),
("時系列予測 トランスフォーマー", "时间序列预测 变换器", r"time series", r"transformer"),
("異常検知 時系列", "异常检测 时间序列", r"anomaly", r"time series"),
("推薦システム 大規模言語モデル", "推荐系统 大语言模型", r"recommend", r"large language model|\bLLMs?\b"),
("知識グラフ 質問応答", "知识图谱 问答", r"knowledge graph", r"question answering"),
("プロンプトエンジニアリング 最適化", "提示工程 优化", r"prompt", r"optimi[sz]"),
("思考の連鎖 推論", "思维链 推理", r"chain[- ]of[- ]thought", r"reasoning"),
("文脈内学習 理論", "上下文学习 理论", r"in-context", r"theor|understanding|why"),
("ハルシネーション 検出", "幻觉 检测", r"hallucinat", r"detect|mitigat"),
("自然言語処理 医療", "自然语言处理 医疗", r"natural language|language model|nlp", r"medical|clinical|health|biomedical"),
]
queries = []
n = 0
for ja, zh, trx, mrx in T:
    gold = [i for i, t in papers if re.search(trx, t, re.I) and re.search(mrx, t, re.I)]
    if not 1 <= len(gold) <= 40:
        continue
    n += 1
    fresh = ja.split()[0] not in x5
    for lang, q in (("ja", ja), ("zh", zh)):
        queries.append({"id": f"m-{lang}-{n:02d}", "language": lang, "category": "multi_term", "query": q,
                        "relevant_papers": gold, "fresh_term": fresh})
(Path(R) / "queries_multi_term.json").write_text(json.dumps({"version": "multi-term-v1", "queries": queries}, ensure_ascii=False, indent=1) + "\n")
print(n, len(queries), sum(1 for q in queries if q["fresh_term"]))
