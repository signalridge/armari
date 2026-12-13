"""Generate queries_single_term.json: single Japanese / Chinese / English CS terms.

Each term appears in three languages (ja, zh, en). The gold set of a
term is every paper (84 manifest papers plus the distractors) whose TITLE matches the
English term's regex below, so the gold is incomplete (abstracts and bodies are not
searched) and recall is a lower bound; use hit@10 and precision@10 from the per-query
top-10 list as well. Terms with fewer than 3 or more than 40 gold papers are skipped.
"""
import json
import re
from pathlib import Path

R = str(Path(__file__).resolve().parent) + '/'
man=json.load(open(R+'manifest.json'))['papers']; dis=json.load(open(R+'distractors.json'))['papers']
papers=[(p['id'],p['title']) for p in man]+[(p['id'],p['title']) for p in dis]
# (ja, zh, en, title regex)
T=[("強化学習","强化学习","reinforcement learning",r"reinforcement learning"),
("拡散モデル","扩散模型","diffusion model",r"diffusion"),
("注意機構","注意力机制","attention mechanism",r"attention"),
("量子化","量化","quantization",r"quantiz"),
("対照学習","对比学习","contrastive learning",r"contrastive"),
("知識蒸留","知识蒸馏","knowledge distillation",r"distill"),
("大規模言語モデル","大语言模型","large language model",r"large language model|\bLLMs?\b"),
("検索拡張生成","检索增强生成","retrieval-augmented generation",r"retrieval[- ]augmented|\bRAG\b"),
("ニューラルネットワーク","神经网络","neural network",r"neural network"),
("グラフニューラルネットワーク","图神经网络","graph neural network",r"graph neural|graph convolution|GNN"),
("連合学習","联邦学习","federated learning",r"federated"),
("敵対的攻撃","对抗攻击","adversarial attack",r"adversarial"),
("推薦システム","推荐系统","recommender system",r"recommend"),
("物体検出","目标检测","object detection",r"object detection|detector"),
("セグメンテーション","图像分割","image segmentation",r"segmentation"),
("音声認識","语音识别","speech recognition",r"speech recognition|\bASR\b"),
("機械翻訳","机器翻译","machine translation",r"translation"),
("転移学習","迁移学习","transfer learning",r"transfer learning"),
("差分プライバシー","差分隐私","differential privacy",r"differential privacy|differentially private"),
("ファインチューニング","微调","fine-tuning",r"fine-?tun"),
("事前学習","预训练","pre-training",r"pre-?train"),
("ロボット","机器人","robot",r"robot"),
("ベンチマーク","基准测试","benchmark",r"benchmark"),
("埋め込み","嵌入","embedding",r"embedding"),
("質問応答","问答","question answering",r"question answering"),
("情報検索","信息检索","information retrieval",r"information retrieval|dense retrieval|passage retrieval"),
("最適化","优化","optimization",r"optimi[sz]"),
("プロンプト","提示词","prompt",r"prompt"),
("幻覚","幻觉","hallucination",r"hallucinat"),
("自己教師あり学習","自监督学习","self-supervised learning",r"self-supervised"),
("敵対的生成ネットワーク","生成对抗网络","generative adversarial network",r"generative adversarial|\bGANs?\b"),
("画像生成","图像生成","image generation",r"image (generation|synthesis)|text-to-image"),
("混合エキスパート","混合专家","mixture of experts",r"mixture[- ]of[- ]experts|\bMoE\b"),
("マルチモーダル","多模态","multimodal",r"multi-?modal|vision-language"),
("ベイズ最適化","贝叶斯","bayesian",r"bayesian"),
("自然言語処理","自然语言处理","natural language processing",r"natural language|language understanding"),
("単語埋め込み","词向量","word embedding",r"word (embedding|vector)|word2vec"),
("系列","序列到序列","sequence to sequence",r"sequence"),
("トランスフォーマー","变换器","transformer",r"transformer"),
("言語モデル","语言模型","language model",r"language model"),
("深層学習","深度学习","deep learning",r"deep learning|deep neural"),
("機械学習","机器学习","machine learning",r"machine learning"),
("畳み込みニューラルネットワーク","卷积神经网络","convolutional neural network",r"convolutional"),
("推論","推理","reasoning",r"reasoning"),
("文書要約","文本摘要","summarization",r"summari"),
("感情分析","情感分析","sentiment analysis",r"sentiment"),
("音声合成","语音合成","speech synthesis",r"text-to-speech|speech synthesis|\bTTS\b"),
("異常検知","异常检测","anomaly detection",r"anomaly"),
("医用画像","医学图像","medical image",r"medical imag"),
("時系列予測","时间序列预测","time series forecasting",r"time series"),
("ドローン","无人机","drone",r"drone|UAV|aerial"),
("量子コンピュータ","量子计算","quantum computing",r"quantum"),
("暗号","密码学","cryptography",r"cryptograph|encryption|homomorphic"),
]

drop = {"大規模言語モデル", "言語モデル", "幻覚", "医用画像", "系列", "最適化", "推論", "ベンチマーク", "埋め込み",
        "機械翻訳", "単語埋め込み", "時系列予測", "畳み込みニューラルネットワーク", "機械学習"}
queries = []
n = 0
for ja, zh, en, rx in T:
    if ja in drop:
        continue
    gold = [i for i, t in papers if re.search(rx, t, re.I)]
    if not 3 <= len(gold) <= 40:
        continue
    n += 1
    for lang, q in (("ja", ja), ("zh", zh), ("en", en)):
        queries.append({"id": f"s-{lang}-{n:02d}", "language": lang, "category": "single_term", "query": q, "relevant_papers": gold})
(Path(R) / "queries_single_term.json").write_text(json.dumps({"version": "single-term-v1", "queries": queries}, ensure_ascii=False, indent=1) + "\n")
print(n, len(queries))
