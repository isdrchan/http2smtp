import React from "react";
import ReactDOM from "react-dom/client";
import App from "./App";
import "./index.css";

// 前端入口：挂载根组件到 #root
ReactDOM.createRoot(document.getElementById("root")!).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>
);
